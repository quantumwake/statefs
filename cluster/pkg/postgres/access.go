// access.go — the facts behind the access views (RFC-0039 §6.3, "Access
// views"): every namespace one seat reaches, and every seat that reaches
// one namespace.
//
// The store decides nothing here. It answers, for each (seat, namespace)
// pair on a page, the facts the ticket path reads: the pin's owner and
// creator, the owner's sponsor, the direct grant row, the live team grant
// rows (also those a direct row replaces), the effective grant from the
// view statefs_effective_grant, and the namespace rules. The API applies
// the ticket's own rule to them (api/access.go), so there is one rule set.
//
// A page holds only pairs the ticket would answer: the namespace is not in
// the trash, the seat is live, and the seat reaches it by one of the
// ticket's routes (seatReach, namespaceReach). The cursor is the last namespace (seat view) or the last
// username (namespace view) of the page.
package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// AccessDirect is a seat's direct grant row. Access none is a row: it wins
// over the teams and it gives no access.
type AccessDirect struct {
	Access string
	Kinds  []string
}

// AccessTeam is one live team grant of the seat on the namespace.
type AccessTeam struct {
	Team   string
	Access string
	Kinds  []string
}

// AccessFact is what the ticket path would read for one seat on one
// namespace.
type AccessFact struct {
	MembershipID string
	Username     string
	MemberKind   string
	IsAdmin      bool

	Namespace     string
	DisplayName   string
	NamespaceKind string
	Owner         *string // owner membership id; nil = no owner
	OwnerUsername string
	CreatedByApp  bool // an application made it: no owner, still gated

	OwnerSponsor       string // the membership that sponsors the owner, or ""
	OwnerSponsorAccess string // read | own

	Rules     *cluster.AllowedKinds // nil = no rules
	Direct    *AccessDirect         // nil = no direct row
	Teams     []AccessTeam          // by team name, byte order
	Effective cluster.EffectiveGrant
}

// Access is the ticket's rule (cluster.SeatAccess) applied to the fact:
// write, read, or "" when the seat does not reach the namespace. The grant
// read here is the fact's own view row, so it cannot fail; SeatAccess's
// error is for the ticket, whose grant read is a query.
func (f AccessFact) Access() string {
	gated := cluster.NeedsGrant(f.Owner, f.CreatedByApp, f.MembershipID)
	sponsor := func() string {
		return cluster.SponsorGrant(cluster.SponsorFor(f.Owner, f.MembershipID, f.OwnerSponsor, f.OwnerSponsorAccess))
	}
	grant := func() (string, error) {
		if !f.Effective.HasAccess() {
			return "", nil
		}

		return f.Effective.Access, nil
	}
	access, _ := cluster.SeatAccess(gated, f.IsAdmin, sponsor, grant)
	return access
}

// AccessPage is one page of facts. Next is empty on the last page.
type AccessPage struct {
	Facts []AccessFact
	Next  string
}

// accessQuerier is a *sql.Tx: the three statements of a page read one
// state of the database.
type accessQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// readPage runs page in a read-only REPEATABLE READ transaction, so the
// reach, the facts and the team rows of one page agree with each other.
func (s *Store) readPage(ctx context.Context, page func(accessQuerier) (AccessPage, error)) (AccessPage, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AccessPage{}, err
	}

	defer func() { _ = tx.Rollback() }()
	out, err := page(tx)
	if err != nil {
		return AccessPage{}, err
	}

	return out, tx.Commit()
}

// AccessPageMax bounds a page. A caller asking for more gets this many.
const AccessPageMax = 500

func accessLimit(limit int) int {
	if limit <= 0 || limit > AccessPageMax {
		return AccessPageMax
	}

	return limit
}

// The reach of the ticket, in SQL that the planner can answer from the
// indexes. A seat reaches a pin when it is an administrator, the owner,
// the sponsor of the owner (read or own), the pin has no owner and no
// creator, it holds a live direct grant that gives access, or it is in a
// team with a live grant on the pin and holds no live direct row there (a
// direct row wins whole, rule 3). Live means of the pin's incarnation: a
// row left by an earlier pin of the same name gives nothing, as in the
// view. The view statefs_effective_grant is the same
// rule; it is not used here because a join on it is not pushed down, and
// a page would compute the whole view. TestAccessViewsMatchStoreReads
// checks that each page holds exactly the pairs this reach gives, against
// the one-pair reads, the view included.
//
// Both clauses name the seat or the namespace by parameter, and join the
// pin inside a subquery rather than read the outer one, so each subquery
// runs once a statement, not once a row. A subquery that reads the outer
// pin runs once a seat, and statefs_grant has no index on namespace: a
// page then scans the whole table once a seat.
// TestAccessViewPagesReadABoundedAmount guards it.

// seatReach is the reach of seat $2 on pin p.
const seatReach = `(
       (SELECT m.is_admin FROM statefs_membership m WHERE m.id = $2)
    OR p.owner_membership_id = $2
    OR (p.owner_membership_id IS NULL AND p.created_by_membership_id IS NULL)
    OR p.owner_membership_id IN (
         SELECT om.id
           FROM statefs_membership om
           JOIN statefs_identity oi ON oi.id = om.identity_id
           LEFT JOIN statefs_invitation ov ON ov.id = oi.invited_by
          WHERE om.sponsor_id = $2
            AND coalesce(ov.sponsor_access, 'own') IN ('read', 'own'))
    OR p.namespace IN (
         SELECT g.namespace
           FROM statefs_grant g
           JOIN statefs_cluster_namespace_pin pg ON pg.namespace = g.namespace AND pg.incarnation = g.incarnation
          WHERE g.membership_id = $2 AND g.access IN ('read', 'write'))
    OR p.namespace IN (
         SELECT tg.namespace
           FROM statefs_team_member tm
           JOIN statefs_team t ON t.id = tm.team_id AND t.tenant_id = tm.tenant_id AND t.name <> ''
           JOIN statefs_team_grant tg ON tg.team_id = t.id AND tg.access IN ('read', 'write')
           JOIN statefs_cluster_namespace_pin p2 ON p2.namespace = tg.namespace
            AND p2.tenant_id = t.tenant_id AND p2.incarnation = tg.incarnation AND p2.deleted_at IS NULL
          WHERE tm.membership_id = $2 AND t.tenant_id = $1 AND p2.tenant_id = $1
            AND NOT EXISTS (SELECT 1 FROM statefs_grant d
                             WHERE d.membership_id = $2 AND d.namespace = tg.namespace AND d.incarnation = p2.incarnation))
)`

// namespaceReach is the reach of seat m on pin p, the namespace $2.
const namespaceReach = `(
       m.is_admin
    OR p.owner_membership_id = m.id
    OR (p.owner_membership_id IS NULL AND p.created_by_membership_id IS NULL)
    OR m.id = (
         SELECT om.sponsor_id
           FROM statefs_membership om
           JOIN statefs_identity oi ON oi.id = om.identity_id
           LEFT JOIN statefs_invitation ov ON ov.id = oi.invited_by
          WHERE om.id = p.owner_membership_id
            AND coalesce(ov.sponsor_access, 'own') IN ('read', 'own'))
    OR m.id IN (
         SELECT g.membership_id
           FROM statefs_grant g
           JOIN statefs_cluster_namespace_pin pg ON pg.namespace = g.namespace AND pg.incarnation = g.incarnation
          WHERE g.namespace = $2 AND g.access IN ('read', 'write'))
    OR m.id IN (
         SELECT tm.membership_id
           FROM statefs_team_grant tg
           JOIN statefs_team t ON t.id = tg.team_id AND t.name <> ''
           JOIN statefs_team_member tm ON tm.team_id = t.id AND tm.tenant_id = t.tenant_id
           JOIN statefs_cluster_namespace_pin p2 ON p2.namespace = tg.namespace
            AND p2.tenant_id = t.tenant_id AND p2.incarnation = tg.incarnation AND p2.deleted_at IS NULL
          WHERE tg.namespace = $2 AND tg.access IN ('read', 'write')
            AND NOT EXISTS (SELECT 1 FROM statefs_grant d
                             WHERE d.membership_id = tm.membership_id AND d.namespace = $2 AND d.incarnation = p2.incarnation))
)`

// SeatAccess answers one page of the namespaces that a seat of tenantID
// reaches, in namespace order after the cursor. An unknown or retired seat,
// or a seat of another tenant, answers an empty page.
func (s *Store) SeatAccess(ctx context.Context, tenantID, membershipID, after string, limit int) (AccessPage, error) {
	page, err := s.readPage(ctx, func(q accessQuerier) (AccessPage, error) {
		return seatPage(ctx, q, tenantID, membershipID, after, accessLimit(limit))
	})
	if err != nil {
		return AccessPage{}, fmt.Errorf("seat access: %w", err)
	}

	return page, nil
}

func seatPage(ctx context.Context, q accessQuerier, tenantID, membershipID, after string, limit int) (AccessPage, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT p.namespace
		   FROM statefs_membership m
		   JOIN statefs_cluster_namespace_pin p ON p.tenant_id = m.tenant_id
		  WHERE m.tenant_id = $1 AND m.id = $2 AND m.retired_at IS NULL
		    AND p.deleted_at IS NULL AND p.namespace > $3
		    AND `+seatReach+`
		  ORDER BY p.namespace
		  LIMIT $4`,
		tenantID, membershipID, after, limit+1)
	if err != nil {
		return AccessPage{}, err
	}

	namespaces, err := scanStrings(rows)
	if err != nil {
		return AccessPage{}, err
	}

	next := ""
	if len(namespaces) > limit {
		namespaces = namespaces[:limit]
		next = namespaces[limit-1]
	}

	seats := make([]string, len(namespaces))
	for i := range seats {
		seats[i] = membershipID
	}

	facts, err := accessFacts(ctx, q, seats, namespaces)
	if err != nil {
		return AccessPage{}, err
	}

	return AccessPage{Facts: facts, Next: next}, nil
}

// NamespaceAccess answers one page of the live seats of tenantID that
// reach a namespace, in username order after the cursor. A username keeps
// that one seat only (the grant window asks for the seats it changes). A namespace of
// another tenant, or in the trash, answers an empty page.
func (s *Store) NamespaceAccess(ctx context.Context, tenantID, namespace, username, after string, limit int) (AccessPage, error) {
	page, err := s.readPage(ctx, func(q accessQuerier) (AccessPage, error) {
		return namespacePage(ctx, q, tenantID, namespace, username, after, accessLimit(limit))
	})
	if err != nil {
		return AccessPage{}, fmt.Errorf("namespace access: %w", err)
	}

	return page, nil
}

func namespacePage(ctx context.Context, q accessQuerier, tenantID, namespace, username, after string, limit int) (AccessPage, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT m.id::text, i.username
		   FROM statefs_cluster_namespace_pin p
		   JOIN statefs_membership m ON m.tenant_id = p.tenant_id AND m.retired_at IS NULL
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE p.tenant_id = $1 AND p.namespace = $2 AND p.deleted_at IS NULL
		    AND i.username > $3 AND ($5 = '' OR i.username = $5)
		    AND `+namespaceReach+`
		  ORDER BY i.username
		  LIMIT $4`,
		tenantID, namespace, after, limit+1, username)
	if err != nil {
		return AccessPage{}, err
	}

	defer rows.Close()
	var seats, names []string
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return AccessPage{}, err
		}

		seats = append(seats, id)
		names = append(names, name)
	}

	if err := rows.Err(); err != nil {
		return AccessPage{}, err
	}

	next := ""
	if len(seats) > limit {
		seats, names = seats[:limit], names[:limit]
		next = names[limit-1]
	}

	namespaces := make([]string, len(seats))
	for i := range namespaces {
		namespaces[i] = namespace
	}

	facts, err := accessFacts(ctx, q, seats, namespaces)
	if err != nil {
		return AccessPage{}, err
	}

	return AccessPage{Facts: facts, Next: next}, nil
}

// accessFacts reads the facts of the pairs (seats[i], namespaces[i]), in
// that order, with two statements: one row a pair, then the team rows.
//
// The view is read once a pair, as EffectiveGrant reads it. OFFSET 0 keeps
// the planner from flattening that read into one join over the whole view:
// flattened, a page of 100 pairs on 1,000 teams of 100 seats computed a
// million view rows (about 20 s); kept apart, each pair uses the indexes
// (about 6 ms for the page). BenchmarkAccessViews measures it.
func accessFacts(ctx context.Context, q accessQuerier, seats, namespaces []string) ([]AccessFact, error) {
	if len(seats) == 0 {
		return []AccessFact{}, nil
	}

	rows, err := q.QueryContext(ctx,
		`SELECT pair.ord, m.id::text, i.username, i.kind, m.is_admin,
		        p.namespace, p.display_name, coalesce(p.scope->>'kind', ''),
		        p.owner_membership_id::text, coalesce(oi.username, ''),
		        p.created_by_membership_id IS NOT NULL,
		        coalesce(om.sponsor_id::text, ''), coalesce(ov.sponsor_access, 'own'),
		        p.allowed_kinds::text,
		        g.access, g.kinds::text,
		        coalesce(eg.access, ''), coalesce(eg.kinds::text, '[]'), coalesce(eg.source::text, '[]')
		   FROM unnest($1::uuid[], $2::text[]) WITH ORDINALITY AS pair(mid, ns, ord)
		   JOIN statefs_membership m ON m.id = pair.mid
		   JOIN statefs_identity i ON i.id = m.identity_id
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = pair.ns
		   LEFT JOIN statefs_membership om ON om.id = p.owner_membership_id
		   LEFT JOIN statefs_identity oi ON oi.id = om.identity_id
		   LEFT JOIN statefs_invitation ov ON ov.id = oi.invited_by
		   LEFT JOIN statefs_grant g ON g.membership_id = pair.mid AND g.namespace = pair.ns AND g.incarnation = p.incarnation
		   LEFT JOIN LATERAL (
		         SELECT v.access, v.kinds, v.source FROM statefs_effective_grant v
		          WHERE v.membership_id = pair.mid AND v.namespace = pair.ns
		         OFFSET 0) eg ON true
		  ORDER BY pair.ord`,
		pq.Array(seats), pq.Array(namespaces))
	if err != nil {
		return nil, fmt.Errorf("access facts: %w", err)
	}

	// A pair can drop out between the page read and this one (a delete,
	// a seat removed): byOrd keeps the team rows on the right fact.
	defer rows.Close()
	facts := make([]AccessFact, 0, len(seats))
	byOrd := map[int64]int{}
	for rows.Next() {
		f, ord, err := scanAccessFact(rows)
		if err != nil {
			return nil, err
		}

		byOrd[ord] = len(facts)
		facts = append(facts, f)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("access facts: %w", err)
	}

	if err := accessTeams(ctx, q, seats, namespaces, facts, byOrd); err != nil {
		return nil, err
	}

	return facts, nil
}

func scanAccessFact(rows *sql.Rows) (AccessFact, int64, error) {
	var (
		f                                 AccessFact
		ord                               int64
		owner, rules, directAccess, dKind sql.NullString
		effAccess, effKinds, effSource    string
	)
	err := rows.Scan(&ord, &f.MembershipID, &f.Username, &f.MemberKind, &f.IsAdmin,
		&f.Namespace, &f.DisplayName, &f.NamespaceKind,
		&owner, &f.OwnerUsername, &f.CreatedByApp,
		&f.OwnerSponsor, &f.OwnerSponsorAccess,
		&rules, &directAccess, &dKind,
		&effAccess, &effKinds, &effSource)
	if err != nil {
		return AccessFact{}, 0, fmt.Errorf("access facts: %w", err)
	}

	if owner.Valid {
		f.Owner = &owner.String
	}

	if f.Rules, err = decodeAllowedKinds(rules); err != nil {
		return AccessFact{}, 0, fmt.Errorf("access facts: %w", err)
	}

	if f.Effective, err = decodeEffective(effAccess, effKinds, effSource); err != nil {
		return AccessFact{}, 0, fmt.Errorf("access facts: %w", err)
	}

	if directAccess.Valid {
		kinds, err := decodeKinds(dKind.String)
		if err != nil {
			return AccessFact{}, 0, fmt.Errorf("access facts: %w", err)
		}

		f.Direct = &AccessDirect{Access: directAccess.String, Kinds: kinds}
	}

	return f, ord, nil
}

// decodeEffective is a row of the view. No row is the zero grant.
func decodeEffective(access, kindsJSON, sourceJSON string) (cluster.EffectiveGrant, error) {
	kinds, err := decodeKinds(kindsJSON)
	if err != nil {
		return cluster.EffectiveGrant{}, err
	}

	source, err := decodeKinds(sourceJSON)
	if err != nil {
		return cluster.EffectiveGrant{}, err
	}

	if access == "" && len(source) == 0 {
		return cluster.EffectiveGrant{}, nil
	}

	return cluster.EffectiveGrant{Access: access, Kinds: kinds, Source: source}, nil
}

// accessTeams adds the live team grant rows of each pair: the same rows
// the view reads (the team in the pin's tenant, the incarnation of the
// pin), also when a direct row replaces them.
func accessTeams(ctx context.Context, q accessQuerier, seats, namespaces []string, facts []AccessFact, byOrd map[int64]int) error {
	rows, err := q.QueryContext(ctx,
		`SELECT pair.ord, t.name, tg.access, tg.kinds::text
		   FROM unnest($1::uuid[], $2::text[]) WITH ORDINALITY AS pair(mid, ns, ord)
		   JOIN statefs_team_member tm ON tm.membership_id = pair.mid
		   JOIN statefs_team t ON t.id = tm.team_id AND t.tenant_id = tm.tenant_id AND t.name <> ''
		   JOIN statefs_team_grant tg ON tg.team_id = t.id AND tg.namespace = pair.ns
		    AND tg.access IN ('read', 'write')
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = tg.namespace
		    AND p.tenant_id = t.tenant_id AND p.incarnation = tg.incarnation AND p.deleted_at IS NULL
		  ORDER BY pair.ord, t.name COLLATE "C"`,
		pq.Array(seats), pq.Array(namespaces))
	if err != nil {
		return fmt.Errorf("access teams: %w", err)
	}

	defer rows.Close()
	for rows.Next() {
		var (
			ord                int64
			name, access, kRaw string
		)
		if err := rows.Scan(&ord, &name, &access, &kRaw); err != nil {
			return fmt.Errorf("access teams: %w", err)
		}

		kinds, err := decodeKinds(kRaw)
		if err != nil {
			return fmt.Errorf("access teams: %w", err)
		}

		i, ok := byOrd[ord]
		if !ok {
			continue
		}

		f := &facts[i]
		f.Teams = append(f.Teams, AccessTeam{Team: name, Access: access, Kinds: kinds})
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("access teams: %w", err)
	}

	return nil
}
