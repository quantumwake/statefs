// allowedkinds.go — the stored half of RFC-0035: the rules on the pin row
// (allowed_kinds) and the kinds on a grant (statefs_grant.kinds).
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// SetAllowedKinds replaces the rules of a namespace; nil removes them. The
// API layer validates the lists. There is no settings_version bump, because
// the member reads the kinds in the ticket.
//
// tenantID is the tenant that the caller may act for, and "" is the
// operator, who may act for each one. The write checks it again: the
// namespace can move to another tenant after the API looked. A namespace
// that is not there, not in that tenant or in the trash answers
// ErrNamespaceNotPinned.
func (s *Store) SetAllowedKinds(ctx context.Context, namespace, tenantID string, rules *cluster.AllowedKinds) error {
	var column any // SQL NULL = no rules
	if rules != nil {
		b, err := json.Marshal(rules)
		if err != nil {
			return fmt.Errorf("marshal allowed kinds: %w", err)
		}

		column = string(b)
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin SET allowed_kinds = $2::jsonb
		  WHERE namespace = $1 AND deleted_at IS NULL AND ($3 = '' OR tenant_id::text = $3)`,
		namespace, column, tenantID)
	if err != nil {
		return fmt.Errorf("set allowed kinds of %q: %w", namespace, err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set allowed kinds of %q: %w", namespace, err)
	}

	if affected == 0 {
		return fmt.Errorf("set allowed kinds of %q: %w", namespace, ErrNamespaceNotPinned)
	}

	return nil
}

// KindsFor reads, in one statement, what a write ticket needs: the rules of
// the namespace (nil = none) and the kinds in this seat's effective write
// grant. A read grant, a direct none, and a team that only reads give no
// write kinds. Owners and administrators use the same kinds.
//
// Each problem is an error, also a pin that is not there or not in the
// tenant of this seat: the caller must not mint a ticket with no limit
// because a read failed, or because the namespace moved away meanwhile.
func (s *Store) KindsFor(ctx context.Context, membershipID, namespace string) (*cluster.AllowedKinds, []string, error) {
	var rulesJSON, grantJSON sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT p.allowed_kinds::text, g.kinds::text
		   FROM statefs_cluster_namespace_pin p
		   JOIN statefs_membership m ON m.id = $1 AND m.tenant_id = p.tenant_id
		   LEFT JOIN statefs_effective_grant g
		     ON g.namespace = p.namespace AND g.membership_id = m.id AND g.access = 'write'
		  WHERE p.namespace = $2`, membershipID, namespace).Scan(&rulesJSON, &grantJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("kinds for %q: %w", namespace, ErrNamespaceNotPinned)
	}

	if err != nil {
		return nil, nil, fmt.Errorf("kinds for %q: %w", namespace, err)
	}

	rules, err := decodeAllowedKinds(rulesJSON)
	if err != nil {
		return nil, nil, fmt.Errorf("kinds for %q: %w", namespace, err)
	}

	if !grantJSON.Valid {
		return rules, nil, nil
	}

	granted, err := decodeKinds(grantJSON.String)
	if err != nil {
		return nil, nil, fmt.Errorf("kinds for %q: %w", namespace, err)
	}

	return rules, granted, nil
}

// UpsertGrantKinds is UpsertGrant that also replaces the kinds of the
// grant. Only the administrator path calls it.
func (s *Store) UpsertGrantKinds(ctx context.Context, membershipID, namespace, access string, kinds []string, createdBy *string) error {
	column := encodeKinds(kinds)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_grant (membership_id, namespace, access, kinds, created_by, incarnation)
		 SELECT $1::uuid, $2, $3, $4::jsonb, $5::uuid, pin.incarnation FROM `+grantPin+`
		 ON CONFLICT (membership_id, namespace) DO UPDATE
		    SET access = EXCLUDED.access, kinds = EXCLUDED.kinds, incarnation = EXCLUDED.incarnation`,
		membershipID, namespace, access, column, createdBy)
	if err != nil {
		return fmt.Errorf("upsert grant kinds: %w", err)
	}

	return grantStored(res, namespace)
}

// decodeAllowedKinds reads the allowed_kinds column. Only SQL NULL means no
// rules. The JSON document null decodes to two empty lists, which permit
// nothing: a strange value must not turn the rules off.
func decodeAllowedKinds(column sql.NullString) (*cluster.AllowedKinds, error) {
	if !column.Valid {
		return nil, nil
	}

	rules := cluster.AllowedKinds{}
	if err := json.Unmarshal([]byte(column.String), &rules); err != nil {
		return nil, fmt.Errorf("decode allowed kinds: %w", err)
	}

	// The wire shape is two lists, never null.
	if rules.Everyone == nil {
		rules.Everyone = []string{}
	}

	if rules.ByGrant == nil {
		rules.ByGrant = []string{}
	}

	return &rules, nil
}

// decodeKinds reads statefs_grant.kinds; the answer is never nil.
func decodeKinds(column string) ([]string, error) {
	kinds := []string{}
	if err := json.Unmarshal([]byte(column), &kinds); err != nil {
		return nil, fmt.Errorf("decode grant kinds: %w", err)
	}

	if kinds == nil {
		return []string{}, nil
	}

	return kinds, nil
}

// encodeKinds writes statefs_grant.kinds. nil is [], never null.
// A string list has no marshal error, so this returns the text only.
func encodeKinds(kinds []string) string {
	if kinds == nil {
		kinds = []string{}
	}

	b, _ := json.Marshal(kinds)
	return string(b)
}
