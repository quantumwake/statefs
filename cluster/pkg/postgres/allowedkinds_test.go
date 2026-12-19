package postgres

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Only SQL NULL means "no rules". Each other value is a limit or an error.
func TestDecodeAllowedKinds(t *testing.T) {
	column := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	for _, tc := range []struct {
		name    string
		column  sql.NullString
		want    *cluster.AllowedKinds
		wantErr bool
	}{
		{"SQL NULL", sql.NullString{}, nil, false},
		{"the two lists", column(`{"everyone":["a"],"by_grant":["b"]}`), &cluster.AllowedKinds{Everyone: []string{"a"}, ByGrant: []string{"b"}}, false},
		{"no lists", column(`{}`), &cluster.AllowedKinds{Everyone: []string{}, ByGrant: []string{}}, false},
		{"JSON null", column(`null`), &cluster.AllowedKinds{Everyone: []string{}, ByGrant: []string{}}, false},
		{"a wrong type", column(`{"everyone":"a"}`), nil, true},
		{"not JSON", column(``), nil, true},
	} {
		got, err := decodeAllowedKinds(tc.column)
		if (err != nil) != tc.wantErr || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v; want %+v, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestGrantKindsColumn(t *testing.T) {
	for in, want := range map[string][]string{`[]`: {}, `null`: {}, `["a","b"]`: {"a", "b"}} {
		if got, err := decodeKinds(in); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("decodeKinds(%s) = %#v, %v", in, got, err)
		}
	}

	if _, err := decodeKinds(`{"a":1}`); err == nil {
		t.Error("decodeKinds accepted an object")
	}

	if got := encodeKinds(nil); got != `[]` {
		t.Errorf("encodeKinds(nil) = %s; the column is NOT NULL and must hold a list", got)
	}
}

// Two grantees can become one seat in a move. The result must not give
// more than one of the two grants gave.
func TestMergeGrantRowsGivesNoExtraKinds(t *testing.T) {
	row := func(access string, kinds ...string) GrantRow {
		return GrantRow{MembershipID: "m", Access: access, Kinds: kinds}
	}

	for _, tc := range []struct {
		name string
		rows []GrantRow
		want GrantRow
	}{
		{"read with kinds, write with none", []GrantRow{row("read", "a"), row("write")}, row("write")},
		{"write with none, read with kinds", []GrantRow{row("write"), row("read", "a")}, row("write")},
		{"write and write", []GrantRow{row("write", "b", "a"), row("write", "a", "c")}, row("write", "a", "b", "c")},
		{"one row", []GrantRow{row("write", "b", "a")}, row("write", "b", "a")},
		{"none then read stays none", []GrantRow{row("none"), row("read", "a")}, row("none")},
		{"read then none stays none", []GrantRow{row("read", "a"), row("none")}, row("none")},
		{"none then write", []GrantRow{row("none"), row("write", "k")}, row("write", "k")},
		{"write then none", []GrantRow{row("write", "k"), row("none")}, row("write", "k")},
	} {
		got := mergeGrantRows(tc.rows)
		if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}

	other := GrantRow{MembershipID: "n", Access: "read"}
	if got := mergeGrantRows([]GrantRow{row("write", "a"), other}); len(got) != 2 {
		t.Errorf("two seats became %+v", got)
	}
}
