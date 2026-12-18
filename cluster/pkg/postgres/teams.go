// teams.go — the stored half of the effective grant (RFC-0039).
//
// ResolveGrant in cluster/teams.go combines one direct row with the team
// rows. This file reads the view statefs_effective_grant, which is that
// function in SQL. A direct row wins whole. Access none is a row and it
// is no access, so HasAccess is false and the listings skip it. With no
// team rows, a read or write direct grant is the same row as before.
package postgres

import (
	"context"
	"fmt"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// EffectiveGrant reads the one effective grant of a seat on a namespace.
// No row is the zero grant: no access, no kinds, no source. A direct none
// is a row whose access is empty and whose source is direct. A read error
// is an error. The caller must not treat it as no access.
func (s *Store) EffectiveGrant(ctx context.Context, membershipID, namespace string) (cluster.EffectiveGrant, error) {
	// One seat and one namespace have one effective grant, or none. Two
	// rows means the view broke that rule. QueryRow would hide it by
	// keeping the first row.
	rows, err := s.db.QueryContext(ctx,
		`SELECT access, kinds::text, source::text
		   FROM statefs_effective_grant
		  WHERE membership_id = $1 AND namespace = $2`,
		membershipID, namespace)
	if err != nil {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
	}

	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
		}

		return cluster.EffectiveGrant{}, nil
	}

	var access, kindsJSON, sourceJSON string
	if err := rows.Scan(&access, &kindsJSON, &sourceJSON); err != nil {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
	}

	if rows.Next() {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: more than one row for %s on %s", membershipID, namespace)
	}

	if err := rows.Err(); err != nil {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
	}

	kinds, err := decodeKinds(kindsJSON)
	if err != nil {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
	}

	source, err := decodeKinds(sourceJSON)
	if err != nil {
		return cluster.EffectiveGrant{}, fmt.Errorf("effective grant: %w", err)
	}

	return cluster.EffectiveGrant{Access: access, Kinds: kinds, Source: source}, nil
}
