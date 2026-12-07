// vaultkeys.go — sealed key material (vault.KeyStore). The vault seals
// before writing; this table never holds plaintext.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// VaultKey answers a named sealed key.
func (s *Store) VaultKey(ctx context.Context, name string) ([]byte, bool, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT sealed FROM statefs_vault_key WHERE name = $1`, name).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("vault key lookup: %w", err)
	}

	return sealed, true, nil
}

// PutVaultKey inserts only if absent and answers the stored row either
// way — concurrent first boots across directory replicas converge on
// one key.
func (s *Store) PutVaultKey(ctx context.Context, name string, sealed []byte) ([]byte, error) {
	var stored []byte
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_vault_key (name, sealed) VALUES ($1, $2)
		 ON CONFLICT (name) DO UPDATE SET name = statefs_vault_key.name
		 RETURNING sealed`, name, sealed).Scan(&stored)
	if err != nil {
		return nil, fmt.Errorf("vault key put: %w", err)
	}

	return stored, nil
}
