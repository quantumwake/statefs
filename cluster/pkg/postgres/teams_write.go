// teams_write.go — create, change and list teams (RFC-0039 step 2).
//
// The tables are in schema.sql. A team, its seats and its grants stay in
// one organization. A team grant stores the pin's incarnation and takes
// the same share lock as a direct grant. A team name is trimmed and
// stored in NFC. It cannot be empty, and it cannot be direct in any case.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ErrTeamName is an empty team name, the name direct in any case, or a
// name with a control or format character.
var ErrTeamName = errors.New("team name is empty or direct")

// ErrTeamNotFound is a missing team in this organization.
var ErrTeamNotFound = errors.New("team not found")

// ErrSeatNotInTenant is a seat that has no membership in the team's
// organization.
var ErrSeatNotInTenant = errors.New("seat is not in this organization")

// TeamRecord is one team and the rows the teams list shows. Counts are
// the lengths of Seats and Grants.
type TeamRecord struct {
	Name      string
	CreatedAt time.Time
	Seats     []string
	Grants    []TeamGrantRecord
}

// TeamGrantRecord is one team grant whose incarnation is the pin's.
type TeamGrantRecord struct {
	Namespace string   `json:"namespace"`
	Access    string   `json:"access"`
	Kinds     []string `json:"kinds"`
}

func teamName(name string) (string, error) {
	canon, ok := cluster.CanonicalTeamName(name)
	if !ok {
		return "", ErrTeamName
	}

	return canon, nil
}

// CreateTeam inserts one team. A repeated name is ErrConflict.
func (s *Store) CreateTeam(ctx context.Context, tenantID, name string, createdBy *string) (TeamRecord, error) {
	name, err := teamName(name)
	if err != nil {
		return TeamRecord{}, err
	}

	var rec TeamRecord
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_team (tenant_id, name, created_by)
		 VALUES ($1::uuid, $2, $3::uuid)
		 RETURNING name, created_at`,
		tenantID, name, createdBy).Scan(&rec.Name, &rec.CreatedAt)
	if err != nil {
		var pqe *pq.Error
		if errors.As(err, &pqe) && pqe.Code == "23514" {
			return TeamRecord{}, ErrTeamName
		}

		return TeamRecord{}, conflictOr(err, "create team")
	}

	rec.Seats = []string{}
	rec.Grants = []TeamGrantRecord{}
	return rec, nil
}

// RenameTeam changes the team name in this organization.
func (s *Store) RenameTeam(ctx context.Context, tenantID, name, newName string) error {
	var err error
	name, err = teamName(name)
	if err != nil {
		return err
	}

	newName, err = teamName(newName)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_team SET name = $3 WHERE tenant_id = $1::uuid AND name = $2`,
		tenantID, name, newName)
	if err != nil {
		var pqe *pq.Error
		if errors.As(err, &pqe) && pqe.Code == "23514" {
			return ErrTeamName
		}

		return conflictOr(err, "rename team")
	}

	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrTeamNotFound
	}

	return nil
}

// DeleteTeam removes the team. Seats and team grants go with it.
func (s *Store) DeleteTeam(ctx context.Context, tenantID, name string) (bool, error) {
	name, err := teamName(name)
	if err != nil {
		return false, err
	}

	res, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_team WHERE tenant_id = $1::uuid AND name = $2`,
		tenantID, name)
	if err != nil {
		return false, fmt.Errorf("delete team: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AddTeamSeat puts a seat of this organization on the team. A seat that
// is already on the team stays. The call is safe to repeat.
func (s *Store) AddTeamSeat(ctx context.Context, tenantID, name, membershipID string, addedBy *string) error {
	name, err := teamName(name)
	if err != nil {
		return err
	}

	var teams int
	err = s.db.QueryRowContext(ctx,
		`WITH team AS (
		   SELECT id, tenant_id FROM statefs_team WHERE tenant_id = $1::uuid AND name = $2
		 ), ins AS (
		   INSERT INTO statefs_team_member (team_id, membership_id, tenant_id, added_by)
		   SELECT id, $3::uuid, tenant_id, $4::uuid FROM team
		   ON CONFLICT (team_id, membership_id) DO NOTHING
		 )
		 SELECT count(*) FROM team`,
		tenantID, name, membershipID, addedBy).Scan(&teams)
	if err != nil {
		var pqe *pq.Error
		if errors.As(err, &pqe) && pqe.Code == "23503" {
			return fmt.Errorf("add team seat: %w", ErrSeatNotInTenant)
		}

		return fmt.Errorf("add team seat: %w", err)
	}

	if teams == 0 {
		return ErrTeamNotFound
	}

	return nil
}

// RemoveTeamSeat takes a seat off the team. false means the seat was
// not on the team. A missing team is ErrTeamNotFound.
func (s *Store) RemoveTeamSeat(ctx context.Context, tenantID, name, membershipID string) (bool, error) {
	name, err := teamName(name)
	if err != nil {
		return false, err
	}

	var teamID string
	err = s.db.QueryRowContext(ctx,
		`SELECT id::text FROM statefs_team WHERE tenant_id = $1::uuid AND name = $2`,
		tenantID, name).Scan(&teamID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrTeamNotFound
	}

	if err != nil {
		return false, fmt.Errorf("remove team seat: %w", err)
	}

	res, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_team_member WHERE team_id = $1::uuid AND membership_id = $2::uuid`,
		teamID, membershipID)
	if err != nil {
		return false, fmt.Errorf("remove team seat: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpsertTeamGrant sets the team's access on a live pin in this
// organization. A read grant stores no kinds. setKinds is false when
// the caller omits kinds: a write keeps the stored kinds, and an insert
// stores none. setKinds true replaces the kinds, and an empty list
// clears them. The row keeps the pin's incarnation.
func (s *Store) UpsertTeamGrant(ctx context.Context, tenantID, name, namespace, access string, kinds []string, setKinds bool, createdBy *string) error {
	name, err := teamName(name)
	if err != nil {
		return err
	}

	if access != cluster.GrantRead && access != cluster.GrantWrite {
		return fmt.Errorf("team grant access must be read or write")
	}

	if access != cluster.GrantWrite || !setKinds {
		kinds = nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("team grant: %w", err)
	}

	defer func() { _ = tx.Rollback() }()
	var incarnation string
	err = tx.QueryRowContext(ctx,
		`SELECT incarnation::text FROM statefs_cluster_namespace_pin
		  WHERE namespace = $1 AND tenant_id = $2::uuid AND deleted_at IS NULL
		  FOR SHARE`,
		namespace, tenantID).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("team grant on %q: %w", namespace, ErrNamespaceNotPinned)
	}

	if err != nil {
		return fmt.Errorf("team grant: %w", err)
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation, created_by)
		 SELECT t.id, $2, $3, $4::jsonb, $5::uuid, $6::uuid
		   FROM statefs_team t
		  WHERE t.tenant_id = $1::uuid AND t.name = $7
		 ON CONFLICT (team_id, namespace) DO UPDATE
		    SET access = EXCLUDED.access,
		        kinds = CASE
		          WHEN EXCLUDED.access <> 'write' THEN '[]'::jsonb
		          WHEN $8::bool THEN EXCLUDED.kinds
		          ELSE statefs_team_grant.kinds
		        END,
		        incarnation = EXCLUDED.incarnation`,
		tenantID, namespace, access, encodeKinds(kinds), incarnation, createdBy, name, setKinds)
	if err != nil {
		return fmt.Errorf("team grant: %w", err)
	}

	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrTeamNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("team grant: %w", err)
	}

	return nil
}

// DeleteTeamGrant removes one team grant. false means the team has no
// grant on that namespace. A missing team is ErrTeamNotFound.
func (s *Store) DeleteTeamGrant(ctx context.Context, tenantID, name, namespace string) (bool, error) {
	name, err := teamName(name)
	if err != nil {
		return false, err
	}

	var teamID string
	err = s.db.QueryRowContext(ctx,
		`SELECT id::text FROM statefs_team WHERE tenant_id = $1::uuid AND name = $2`,
		tenantID, name).Scan(&teamID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrTeamNotFound
	}

	if err != nil {
		return false, fmt.Errorf("delete team grant: %w", err)
	}

	res, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_team_grant WHERE team_id = $1::uuid AND namespace = $2`,
		teamID, namespace)
	if err != nil {
		return false, fmt.Errorf("delete team grant: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// TeamGrantNames answers the team grants of this life on one seat and
// namespace. The names are in byte order. A trashed pin of this life
// counts: a restore would apply the team grant if the direct grant were
// gone. A grant from another life does not count.
func (s *Store) TeamGrantNames(ctx context.Context, membershipID, namespace string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.name
		   FROM statefs_team_member tm
		   JOIN statefs_team t
		     ON t.id = tm.team_id AND t.tenant_id = tm.tenant_id AND t.name <> ''
		   JOIN statefs_team_grant tg
		     ON tg.team_id = t.id AND tg.namespace = $2 AND tg.access IN ('read', 'write')
		   JOIN statefs_cluster_namespace_pin p
		     ON p.namespace = tg.namespace AND p.tenant_id = t.tenant_id
		    AND p.incarnation = tg.incarnation
		  WHERE tm.membership_id = $1::uuid
		  ORDER BY t.name COLLATE "C"`,
		membershipID, namespace)
	if err != nil {
		return nil, fmt.Errorf("team grant names: %w", err)
	}

	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("team grant names: %w", err)
		}

		names = append(names, name)
	}

	return names, rows.Err()
}

// ListTeams answers the teams of one organization. membershipID limits
// the list to teams that seat is in. An empty membershipID is every team.
// A grant whose incarnation is not the pin's is absent. A seat's own
// list also omits a grant that the seat's direct grant of this life
// hides, including access none.
func (s *Store) ListTeams(ctx context.Context, tenantID, membershipID string) ([]TeamRecord, error) {
	var member any
	if membershipID != "" {
		member = membershipID
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT t.name, t.created_at,
		        COALESCE((
		          SELECT json_agg(i.username ORDER BY i.username COLLATE "C")
		            FROM statefs_team_member tm
		            JOIN statefs_membership m ON m.id = tm.membership_id AND m.tenant_id = tm.tenant_id
		            JOIN statefs_identity i ON i.id = m.identity_id
		           WHERE tm.team_id = t.id
		        ), '[]'::json),
		        COALESCE((
		          SELECT json_agg(json_build_object(
		                   'namespace', tg.namespace,
		                   'access', tg.access,
		                   'kinds', CASE WHEN tg.access = 'write' THEN tg.kinds ELSE '[]'::jsonb END
		                 ) ORDER BY tg.namespace COLLATE "C")
		            FROM statefs_team_grant tg
		            JOIN statefs_cluster_namespace_pin p
		              ON p.namespace = tg.namespace AND p.tenant_id = t.tenant_id
		             AND p.incarnation = tg.incarnation
		           WHERE tg.team_id = t.id
		             AND ($2::uuid IS NULL OR NOT EXISTS (
		                   SELECT 1 FROM statefs_grant g
		                    WHERE g.membership_id = $2::uuid
		                      AND g.namespace = tg.namespace
		                      AND g.incarnation = tg.incarnation
		                 ))
		        ), '[]'::json)
		   FROM statefs_team t
		  WHERE t.tenant_id = $1::uuid
		    AND ($2::uuid IS NULL OR EXISTS (
		          SELECT 1 FROM statefs_team_member tm
		           WHERE tm.team_id = t.id AND tm.membership_id = $2::uuid
		        ))
		  ORDER BY t.name COLLATE "C"`,
		tenantID, member)
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}

	defer rows.Close()
	out := []TeamRecord{}
	for rows.Next() {
		var rec TeamRecord
		var seats, grants []byte
		if err := rows.Scan(&rec.Name, &rec.CreatedAt, &seats, &grants); err != nil {
			return nil, fmt.Errorf("list teams: %w", err)
		}

		rec.Seats = []string{}
		if err := json.Unmarshal(seats, &rec.Seats); err != nil {
			return nil, fmt.Errorf("list teams: %w", err)
		}

		rec.Grants = []TeamGrantRecord{}
		if err := json.Unmarshal(grants, &rec.Grants); err != nil {
			return nil, fmt.Errorf("list teams: %w", err)
		}

		for i := range rec.Grants {
			if rec.Grants[i].Kinds == nil {
				rec.Grants[i].Kinds = []string{}
			}
		}

		out = append(out, rec)
	}

	return out, rows.Err()
}
