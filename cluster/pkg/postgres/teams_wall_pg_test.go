package postgres

import (
	"errors"
	"slices"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestTeamWritesStayInTheTenant is the tenant wall on the team writes.
// A pin, a rename, a delete, and a list in one organization do not
// touch the other. A trashed pin takes no new team grant. A team grant
// whose pin belongs to another organization does not count for rule 8.
func TestTeamWritesStayInTheTenant(t *testing.T) {
	f := newFixture(t)
	acme := f.tenant("acme", "")
	other := f.tenant("other", "")
	ana := f.seat("ana", acme.ID)
	lee := f.seat("lee", other.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: acme.ID, owner: &ana.ID})
	f.pin(pinSpec{namespace: "ledger", tenantID: other.ID, owner: &lee.ID})

	if _, err := f.store.CreateTeam(f.ctx, acme.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.CreateTeam(f.ctx, other.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.CreateTeam(f.ctx, other.ID, "secret", nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.AddTeamSeat(f.ctx, acme.ID, "reviewers", ana.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.AddTeamSeat(f.ctx, other.ID, "reviewers", lee.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, other.ID, "reviewers", "orders", cluster.GrantRead, nil, false, nil); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("pin of another organization: %v", err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, acme.ID, "reviewers", "orders", cluster.GrantRead, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, acme.ID, "missing", "orders", cluster.GrantRead, nil, false, nil); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("missing team: %v", err)
	}

	teamB := f.makeTeam(other.ID, "outsider")
	f.addToTeam(teamB, other.ID, lee.ID)
	f.teamGrant(teamB, "orders", cluster.GrantRead, nil)
	names, err := f.store.TeamGrantNames(f.ctx, lee.ID, "orders")
	if err != nil || len(names) != 0 {
		t.Fatalf("a grant on another organization's pin counted: %v %v", names, err)
	}

	if _, err := f.store.TrashNamespace(f.ctx, "orders", nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.UpsertTeamGrant(f.ctx, acme.ID, "reviewers", "orders", cluster.GrantWrite, nil, false, nil); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("trashed pin: %v", err)
	}

	listed, err := f.store.ListTeams(f.ctx, acme.ID, "")
	if err != nil || len(listed) != 1 || listed[0].Name != "reviewers" {
		t.Fatalf("acme list %v %v", teamNames(listed), err)
	}

	if err := f.store.RenameTeam(f.ctx, acme.ID, "reviewers", "editors"); err != nil {
		t.Fatal(err)
	}

	kept, err := f.store.ListTeams(f.ctx, other.ID, "")
	if err != nil || !slices.Equal(teamNames(kept), []string{"outsider", "reviewers", "secret"}) {
		t.Fatalf("rename crossed the tenant: %v %v", teamNames(kept), err)
	}

	deleted, err := f.store.DeleteTeam(f.ctx, acme.ID, "editors")
	if err != nil || !deleted {
		t.Fatalf("delete %v %v", deleted, err)
	}

	kept, err = f.store.ListTeams(f.ctx, other.ID, "")
	if err != nil || !slices.Equal(teamNames(kept), []string{"outsider", "reviewers", "secret"}) {
		t.Fatalf("delete crossed the tenant: %v %v", teamNames(kept), err)
	}

	if _, err := f.store.DeleteTeamGrant(f.ctx, other.ID, "Direct", "ledger"); !errors.Is(err, ErrTeamName) {
		t.Fatalf("delete grant direct: %v", err)
	}

	if _, err := f.store.RemoveTeamSeat(f.ctx, other.ID, " ", lee.ID); !errors.Is(err, ErrTeamName) {
		t.Fatalf("remove seat blank: %v", err)
	}

	removed, err := f.store.DeleteTeamGrant(f.ctx, other.ID, "reviewers", "no-such")
	if err != nil || removed {
		t.Fatalf("missing grant removed=%v %v", removed, err)
	}

	if _, err := f.store.CreateTeam(f.ctx, acme.ID, "secret", nil); err != nil {
		t.Fatal(err)
	}

	deleted, err = f.store.DeleteTeam(f.ctx, acme.ID, "secret")
	if err != nil || !deleted {
		t.Fatalf("delete secret %v %v", deleted, err)
	}

	kept, err = f.store.ListTeams(f.ctx, other.ID, "")
	if err != nil || !slices.Contains(teamNames(kept), "secret") {
		t.Fatalf("delete of the same name crossed the tenant: %v %v", teamNames(kept), err)
	}
}
