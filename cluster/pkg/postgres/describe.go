package postgres

import (
	"context"
	"fmt"
)

// TableInfo is one backing-store table: its name and column definitions.
// The shape is deliberately backend-agnostic — an etcd or DynamoDB referee
// would describe key prefixes / tables the same way, so the console's
// "database structure" view never changes shape when the backend does.
type TableInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
}

// StoreInfo describes the directory's backing store for the console.
type StoreInfo struct {
	Backend string      `json:"backend"`
	Tables  []TableInfo `json:"tables"`
}

// Describe reports the store's structure: every statefs_cluster_* table
// with its columns and types, straight from the catalog (so it can never
// drift from the real schema).
func (s *Store) Describe(ctx context.Context) (StoreInfo, error) {
	info := StoreInfo{Backend: "postgres"}

	rows, err := s.db.QueryContext(ctx, `
		SELECT table_name, column_name, data_type
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name LIKE 'statefs_cluster_%'
		 ORDER BY table_name, ordinal_position`)
	if err != nil {
		return info, fmt.Errorf("describe: %w", err)
	}

	defer rows.Close()
	var cur *TableInfo
	for rows.Next() {
		var table, column, dtype string
		if err := rows.Scan(&table, &column, &dtype); err != nil {
			return info, err
		}

		if cur == nil || cur.Name != table {
			info.Tables = append(info.Tables, TableInfo{Name: table})
			cur = &info.Tables[len(info.Tables)-1]
		}

		cur.Columns = append(cur.Columns, column+" "+dtype)
	}

	return info, rows.Err()
}
