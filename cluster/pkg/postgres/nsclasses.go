// nsclasses.go — the tenant namespace search with CLASS groups: the
// console's Namespaces list filtered to one group (Shared, Private, any
// other class a product writes, or Data = no class at all) and the
// number of namespaces in each group.
//
// A class is a label a PRODUCT writes into a namespace's scope under the
// key "class", as an array of strings (for example a chat product writes
// ["shared"] on its channels and ["private","session"] on an agent's
// session records). The core never knows any product's class names: it
// only answers "which namespaces carry class X", "which carry none", and
// "how many of each". Classes are NOT exclusive — one namespace can be in
// several groups — and a class is a DISPLAY label, never an access rule:
// who may read a namespace is decided only by grants (D-A10 below).
//
// The one rule this file exists to keep: the class page and the class
// counts are narrowed by EXACTLY the WHERE clause FindByName has always
// used — the tenant wall (the pin's own tenant_id) and the D-A10 viewer
// narrowing — because both are built from tenantNamespaceBase, the single
// definition of that set. A count can therefore never be larger than what
// the same caller's ?q= search lists, and never name a class that only
// appears on namespaces the caller cannot list.
package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

// ClassKey is the scope key products write a namespace's classes under.
const ClassKey = "class"

// classCountCap bounds the per-class list a count answers: a product that
// wrote a unique class per namespace would otherwise turn one count into a
// listing of every namespace. The busiest classes come first; Truncated
// says the cap was hit.
const classCountCap = 50

// TenantNamespaceFilter is one tenant-plane namespace search: FindByName's
// filters (tenant, name, owner, the D-A10 viewer, order, page) plus the
// class filter. Class and Unclassified are mutually exclusive — the API
// refuses both together before the store is called; here Class wins.
type TenantNamespaceFilter struct {
	TenantID string // the tenant wall; required
	Query    string // display-name substring or namespace prefix; "" = no filter
	// Tags: Query also matches a part of one of the tags (scope.tags). No
	// index helps here, so it reads the tags of every pin of the tenant:
	// 100 to 110 ms on 100,000 pins, against 8.5 ms for the names alone
	// (measured 2026-12-16). A caller that searches while a person types
	// must wait for a pause, as the console does.
	Tags  bool
	Owner string // owner membership id; "" = no filter
	// Viewer is D-A10's narrowing: the caller's membership id, or "" for
	// the operator and an admin seat (the whole tenant wall).
	Viewer       string
	Class        string // scope.class contains this; "" = no class filter
	Unclassified bool   // scope carries no class (the console's Data group)
	Order        string // "" | "last_append" (namespaceFindOrderBy)
	Limit        int
	Offset       int
}

// ClassCount is one class and how many of the caller's namespaces carry it.
type ClassCount struct {
	Class string `json:"class"`
	Count int    `json:"count"`
}

// NamespaceClassCounts is the size of every group the caller can see,
// over the same name/owner search as the page (but not its class filter,
// so the numbers of all groups can be shown together).
type NamespaceClassCounts struct {
	All          int          `json:"all"`          // every namespace the search lists
	Unclassified int          `json:"unclassified"` // those with no class (Data)
	Classes      []ClassCount `json:"classes"`      // per class, busiest first, at most classCountCap
	Truncated    bool         `json:"truncated"`    // more classes exist than Classes holds
	// Total is the size of the filtered set the page itself walks (the
	// class filter applied) — the pager's total. The API answers it beside
	// the page rather than inside the counts object.
	Total int `json:"-"`
}

// classElems normalizes scope.class to a JSON array: an array stays as
// is, a lone string becomes a one-element array (a tolerant reader for a
// product that wrote "shared" rather than ["shared"]), and anything else
// — absent, null, a number — is no classes at all.
const classElems = `(CASE jsonb_typeof(p.scope->'class')
		WHEN 'array'  THEN p.scope->'class'
		WHEN 'string' THEN jsonb_build_array(p.scope->'class')
		ELSE '[]'::jsonb END)`

// tagMatches is the tag half of the search: $2 is a part of one tag. Tags
// are scope.tags, a list of strings by convention; a lone string counts as
// one tag and anything else as none, like the classes.
const tagMatches = `EXISTS (SELECT 1 FROM jsonb_array_elements(CASE jsonb_typeof(p.scope->'tags')
		WHEN 'array'  THEN p.scope->'tags'
		WHEN 'string' THEN jsonb_build_array(p.scope->'tags')
		ELSE '[]'::jsonb END) tag
	WHERE jsonb_typeof(tag) = 'string' AND tag #>> '{}' ILIKE '%' || $2 || '%')`

// classElemOK keeps only non-empty string elements as classes.
const classElemOK = `jsonb_typeof(e) = 'string' AND e #>> '{}' <> ''`

// unclassifiedPredicate is the Data group: no class string at all. Every
// namespace is therefore either in Data or in at least one class group.
const unclassifiedPredicate = `NOT EXISTS (SELECT 1 FROM jsonb_array_elements(` + classElems + `) e WHERE ` + classElemOK + `)`

// seatGrantVisible is true when the viewer has read or write on
// p.namespace. The viewer argument is "$3" or "$4". A direct row wins.
// none is not access. With no direct row, a team grant of read or write
// counts. A grant of another incarnation does not count, direct or
// team. A direct grant from another life does not hide a team grant.
// A team grant of another tenant does not count. An empty viewer
// matches no row. The outer query already drops a trashed pin.
//
// The direct set and the team set are named by the seat, so each runs
// once for the statement. seat_teams is materialized so the planner
// starts at statefs_team_member_seat and does not read every team
// grant first. A join of statefs_effective_grant on membership_id did
// that. The list asks only whether the access is read or write, so
// write and read are the same answer.
func seatGrantVisible(viewer string) string {
	return `p.namespace IN (
		         SELECT g.namespace
		           FROM statefs_grant g
		           JOIN statefs_cluster_namespace_pin gp
		             ON gp.namespace = g.namespace
		            AND gp.incarnation = g.incarnation
		            AND gp.deleted_at IS NULL
		          WHERE g.membership_id = NULLIF(` + viewer + `, '')::uuid
		            AND g.access IN ('read', 'write'))
		       OR p.namespace IN (
		         WITH seat_teams AS MATERIALIZED (
		           SELECT tm.team_id, tm.tenant_id
		             FROM statefs_team_member tm
		            WHERE tm.membership_id = NULLIF(` + viewer + `, '')::uuid
		         )
		         SELECT tg.namespace
		           FROM seat_teams st
		           JOIN statefs_team t
		             ON t.id = st.team_id AND t.tenant_id = st.tenant_id AND t.name <> ''
		           JOIN statefs_team_grant tg
		             ON tg.team_id = st.team_id AND tg.access IN ('read', 'write')
		           JOIN statefs_cluster_namespace_pin tp
		             ON tp.namespace = tg.namespace AND tp.tenant_id = t.tenant_id
		            AND tp.incarnation = tg.incarnation AND tp.deleted_at IS NULL
		          WHERE NOT EXISTS (
		                  SELECT 1 FROM statefs_grant dg
		                   WHERE dg.membership_id = NULLIF(` + viewer + `, '')::uuid
		                     AND dg.namespace = tg.namespace
		                     AND dg.incarnation = tp.incarnation))`
}

// tenantNamespaceBase answers the FROM (with its joins) and the WHERE of
// the caller's narrowed set, and their arguments ($1..$4). It is THE
// definition of what a tenant-plane search may list — FindByName, the
// class page and the class counts all build on it, so they cannot drift:
//
//   - the tenant wall: the pin's own tenant_id, never the scope blob;
//   - live namespaces only (the trash is its own listing);
//   - the name search (with f.Tags, also the tags) and the owner filter;
//   - D-A10 (RFC-0019 §15.6/§15.10/§16): a non-empty viewer sees a pin it
//     owns, an unowned pin with no creator (operator-made), a pin it holds
//     a grant on, or a pin whose owner it sponsors — handleTicket's rule.
//
// The grant check is seatGrantVisible. It does not add a row. A pin
// the seat reaches through two teams is still one pin, so a count stays
// honest. statefs_membership's key is its id, so the owner join is one
// row. A direct none is not access. With no team row and no none row,
// the check is the same as a statefs_grant row of read or write.
func tenantNamespaceBase(f TenantNamespaceFilter) (from, where string, args []any) {
	from = `
		   FROM statefs_cluster_namespace_pin p
		   LEFT JOIN statefs_membership owner_m ON owner_m.id = p.owner_membership_id`
	tags := ""
	if f.Tags {
		tags = ` OR ` + tagMatches
	}

	where = `
		  WHERE p.tenant_id = $1
		    AND p.deleted_at IS NULL
		    AND ($2 = '' OR p.display_name ILIKE '%' || $2 || '%' OR p.namespace::text LIKE $2 || '%'` + tags + `)
		    AND ($3 = '' OR p.owner_membership_id::text = $3)
		    AND ($4 = '' OR p.owner_membership_id::text = $4
		         OR (p.owner_membership_id IS NULL AND p.created_by_membership_id IS NULL)
		         OR ` + seatGrantVisible("$4") + ` OR owner_m.sponsor_id::text = $4)`
	return from, where, []any{f.TenantID, f.Query, f.Owner, f.Viewer}
}

// classPredicate answers f's class filter as a boolean SQL expression
// (TRUE when f filters nothing), appending its arguments. A named class is
// GIN-indexed containment (idx_pin_scope, jsonb_ops) — the array form
// products write, or the lone-string form classElems also reads. Data is
// a negation, which no index serves; it rides the tenant index instead.
func classPredicate(f TenantNamespaceFilter, args []any) (string, []any, error) {
	if f.Class != "" {
		asArray, err := json.Marshal(map[string]any{ClassKey: []string{f.Class}})
		if err != nil {
			return "", nil, err
		}

		asString, err := json.Marshal(map[string]any{ClassKey: f.Class})
		if err != nil {
			return "", nil, err
		}

		n := len(args)
		pred := `(p.scope @> $` + strconv.Itoa(n+1) + `::jsonb OR p.scope @> $` + strconv.Itoa(n+2) + `::jsonb)`
		return pred, append(args, string(asArray), string(asString)), nil
	}

	if f.Unclassified {
		return unclassifiedPredicate, args, nil
	}

	return "TRUE", args, nil
}

// FindTenantNamespaces is the tenant-plane namespace page: FindByName's
// narrowed set (tenantNamespaceBase), further filtered to one class or to
// Data, ordered and paged. The class filter is one more clause in the
// SAME WHERE, so LIMIT/OFFSET page the narrowed, filtered set — never a
// short page padded from rows the caller cannot see.
func (s *Store) FindTenantNamespaces(ctx context.Context, f TenantNamespaceFilter) ([]NamespaceMeta, error) {
	limit, offset := clampPage(f.Limit, f.Offset)
	from, where, args := tenantNamespaceBase(f)
	pred, args, err := classPredicate(f, args)
	if err != nil {
		return nil, fmt.Errorf("find tenant namespaces: %w", err)
	}

	n := len(args)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pinColumnsP+from+where+`
		    AND `+pred+`
		  ORDER BY `+namespaceFindOrderBy(f.Order, "p.")+`
		  LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2),
		append(args, limit, offset)...)
	if err != nil {
		return nil, fmt.Errorf("find tenant namespaces: %w", err)
	}

	return collectPins(rows)
}

// NamespaceClassCounts answers how many namespaces the caller can list in
// each group, over f's tenant, name search, owner and viewer — the exact
// set FindTenantNamespaces pages (tenantNamespaceBase) — ignoring f's class
// filter for every number except Total, which applies it. Two statements:
// the whole-set numbers, then one row per class (a namespace counted once
// per class even if a product repeated a class in its array).
//
// Like FindNamespaces' total, this is a counting pass over the caller's
// narrowed set — fine at today's per-tenant namespace counts; a tenant
// with millions of namespaces would want approximate or cached counts,
// left as future work.
func (s *Store) NamespaceClassCounts(ctx context.Context, f TenantNamespaceFilter) (NamespaceClassCounts, error) {
	var out NamespaceClassCounts
	from, where, args := tenantNamespaceBase(f)
	pred, totalArgs, err := classPredicate(f, args)
	if err != nil {
		return out, fmt.Errorf("namespace class counts: %w", err)
	}

	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*),
		        count(*) FILTER (WHERE `+unclassifiedPredicate+`),
		        count(*) FILTER (WHERE `+pred+`)`+from+where,
		totalArgs...).Scan(&out.All, &out.Unclassified, &out.Total); err != nil {
		return out, fmt.Errorf("namespace class counts: totals: %w", err)
	}

	n := len(args)
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.class, count(*) FROM (
		   SELECT DISTINCT p.namespace, e #>> '{}' AS class`+from+`
		   CROSS JOIN LATERAL jsonb_array_elements(`+classElems+`) e`+where+`
		    AND `+classElemOK+`
		 ) c
		 GROUP BY c.class
		 ORDER BY count(*) DESC, c.class
		 LIMIT $`+strconv.Itoa(n+1),
		append(args, classCountCap+1)...)
	if err != nil {
		return out, fmt.Errorf("namespace class counts: classes: %w", err)
	}

	defer rows.Close()
	out.Classes = []ClassCount{}
	for rows.Next() {
		var cc ClassCount
		if err := rows.Scan(&cc.Class, &cc.Count); err != nil {
			return out, fmt.Errorf("namespace class counts: scan: %w", err)
		}

		out.Classes = append(out.Classes, cc)
	}

	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("namespace class counts: %w", err)
	}

	if len(out.Classes) > classCountCap {
		out.Classes, out.Truncated = out.Classes[:classCountCap], true
	}

	return out, nil
}
