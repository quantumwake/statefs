package postgres

import (
	"errors"
	"slices"
	"testing"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestTeamStoreRoundTrip is the team tables through the store. A repeated
// add is safe. A read grant keeps no kinds. A grant from another life of
// the pin is absent from the list.
func TestTeamStoreRoundTrip(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	other := f.tenant("other", "")
	ana := f.seat("ana", tn.ID)
	lee := f.seat("lee", tn.ID)
	outsider := f.seat("out", other.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID, displayName: "orders"})

	for _, name := range []string{"", "direct"} {
		if _, err := f.store.CreateTeam(f.ctx, tn.ID, name, nil); !errors.Is(err, ErrTeamName) {
			t.Fatalf("create %q: %v", name, err)
		}
	}

	if _, err := f.store.CreateTeam(f.ctx, tn.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.CreateTeam(f.ctx, tn.ID, "reviewers", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("repeat create: %v", err)
	}

	if _, err := f.store.CreateTeam(f.ctx, tn.ID, "readers", nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.AddTeamSeat(f.ctx, tn.ID, "reviewers", ana.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.AddTeamSeat(f.ctx, tn.ID, "reviewers", ana.ID, nil); err != nil {
		t.Fatalf("repeat add: %v", err)
	}

	if err := f.store.AddTeamSeat(f.ctx, tn.ID, "reviewers", outsider.ID, nil); !errors.Is(err, ErrSeatNotInTenant) {
		t.Fatalf("other tenant seat: %v", err)
	}

	if err := f.store.AddTeamSeat(f.ctx, tn.ID, "missing", ana.ID, nil); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("missing team: %v", err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	listed, err := f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(listed) != 1 || len(listed[0].Grants) != 1 || len(listed[0].Grants[0].Kinds) != 0 {
		t.Fatalf("omitted kinds on insert: %+v %v", listed, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	listed, err = f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(listed) != 1 || len(listed[0].Grants) != 1 || !slices.Equal(listed[0].Grants[0].Kinds, []string{"post.decision"}) {
		t.Fatalf("omitted kinds cleared the stored kinds: %+v %v", listed, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, []string{}, true, nil); err != nil {
		t.Fatal(err)
	}

	listed, err = f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(listed[0].Grants) != 1 || len(listed[0].Grants[0].Kinds) != 0 {
		t.Fatalf("explicit empty kinds: %+v %v", listed, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantNone, nil, false, nil); err == nil {
		t.Fatal("a team grant accepted none")
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "missing", cluster.GrantRead, nil, false, nil); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("missing pin: %v", err)
	}

	listed, err = f.store.ListTeams(f.ctx, tn.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(listed) != 2 || listed[0].Name != "readers" || listed[1].Name != "reviewers" {
		t.Fatalf("names %v", teamNames(listed))
	}

	if !slices.Equal(listed[1].Seats, []string{"ana"}) || len(listed[1].Grants) != 1 {
		t.Fatalf("reviewers %+v", listed[1])
	}

	if listed[1].Grants[0].Access != cluster.GrantWrite || !slices.Equal(listed[1].Grants[0].Kinds, []string{"post.decision"}) {
		t.Fatalf("write grant %+v", listed[1].Grants[0])
	}

	names, err := f.store.TeamGrantNames(f.ctx, ana.ID, "orders")
	if err != nil || !slices.Equal(names, []string{"reviewers"}) {
		t.Fatalf("team names %v %v", names, err)
	}

	own, err := f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(own) != 1 || own[0].Name != "reviewers" {
		t.Fatalf("ana teams %+v %v", own, err)
	}

	none, err := f.store.ListTeams(f.ctx, tn.ID, lee.ID)
	if err != nil || len(none) != 0 {
		t.Fatalf("lee teams %+v %v", none, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantRead, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	var stored string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT kinds::text FROM statefs_team_grant g
		   JOIN statefs_team t ON t.id = g.team_id
		  WHERE t.tenant_id = $1 AND t.name = 'reviewers' AND g.namespace = 'orders'`,
		tn.ID).Scan(&stored); err != nil || stored != "[]" {
		t.Fatalf("a read keeps the write kinds: %s %v", stored, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantRead, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	own, err = f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(own) != 1 || len(own[0].Grants) != 1 {
		t.Fatalf("after read %+v %v", own, err)
	}

	if own[0].Grants[0].Access != cluster.GrantRead || len(own[0].Grants[0].Kinds) != 0 {
		t.Fatalf("read grant %+v", own[0].Grants[0])
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_team_grant SET incarnation = gen_random_uuid() WHERE namespace = 'orders'`); err != nil {
		t.Fatal(err)
	}

	own, err = f.store.ListTeams(f.ctx, tn.ID, ana.ID)
	if err != nil || len(own[0].Grants) != 0 {
		t.Fatalf("stale grant still listed: %+v %v", own, err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, tn.ID, "reviewers", "orders", cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	removed, err := f.store.DeleteTeamGrant(f.ctx, tn.ID, "reviewers", "orders")
	if err != nil || !removed {
		t.Fatalf("delete grant removed=%v %v", removed, err)
	}

	removed, err = f.store.RemoveTeamSeat(f.ctx, tn.ID, "reviewers", ana.ID)
	if err != nil || !removed {
		t.Fatalf("remove seat removed=%v %v", removed, err)
	}

	if _, err := f.store.RemoveTeamSeat(f.ctx, tn.ID, "reviewers", ana.ID); err != nil {
		t.Fatalf("second remove: %v", err)
	}

	if err := f.store.RenameTeam(f.ctx, tn.ID, "reviewers", "editors"); err != nil {
		t.Fatal(err)
	}

	if err := f.store.RenameTeam(f.ctx, tn.ID, "editors", "readers"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto readers: %v", err)
	}

	deleted, err := f.store.DeleteTeam(f.ctx, tn.ID, "editors")
	if err != nil || !deleted {
		t.Fatalf("delete editors %v %v", deleted, err)
	}

	listed, err = f.store.ListTeams(f.ctx, tn.ID, "")
	if err != nil || len(listed) != 1 || listed[0].Name != "readers" {
		t.Fatalf("after delete %+v %v", listed, err)
	}
}

// TestTeamNameShape is the name rule in Go and in the check. The stored
// name is trimmed and NFC. direct is refused in any case. A control
// character and a zero-width character are refused. A raw insert of
// those names fails the check too.
func TestTeamNameShape(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	for _, name := range []string{"", "direct", "Direct", " DIRECT ", "di\u200brect", "rev\u0000iew"} {
		if _, err := f.store.CreateTeam(f.ctx, tn.ID, name, nil); !errors.Is(err, ErrTeamName) {
			t.Fatalf("create %q: %v", name, err)
		}
	}

	rec, err := f.store.CreateTeam(f.ctx, tn.ID, " \u00a0reviewers ", nil)
	if err != nil || rec.Name != "reviewers" {
		t.Fatalf("trimmed: %+v %v", rec, err)
	}

	rec, err = f.store.CreateTeam(f.ctx, tn.ID, "e\u0301quipe", nil)
	if err != nil || rec.Name != "\u00e9quipe" {
		t.Fatalf("nfc: %q %v", rec.Name, err)
	}

	if _, err := f.store.CreateTeam(f.ctx, tn.ID, "\u00e9quipe", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("nfc twin: %v", err)
	}

	for _, name := range []string{"Direct", " reviewers ", "di\u200brect", "a\u0007", "e\u0301quipe", "\u00a0reviewers"} {
		_, err := f.store.db.ExecContext(f.ctx,
			`INSERT INTO statefs_team (tenant_id, name) VALUES ($1::uuid, $2)`, tn.ID, name)
		var pqe *pq.Error
		if !errors.As(err, &pqe) || pqe.Code != "23514" {
			t.Fatalf("check %q: %v", name, err)
		}
	}
}

func teamNames(teams []TeamRecord) []string {
	out := make([]string, len(teams))
	for i, team := range teams {
		out[i] = team.Name
	}

	return out
}
