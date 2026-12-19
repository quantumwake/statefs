package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// notAString is a column value Scan cannot store in a string or a byte slice.
type notAString struct{}

// TestTeamStoreRejectsABadName is the name check in front of each write.
// The check returns before the store touches the database.
func TestTeamStoreRejectsABadName(t *testing.T) {
	s := &Store{}
	ctx := context.Background()
	if err := s.RenameTeam(ctx, "t", "direct", "editors"); !errors.Is(err, ErrTeamName) {
		t.Fatalf("old name: %v", err)
	}

	if err := s.RenameTeam(ctx, "t", "editors", "Direct"); !errors.Is(err, ErrTeamName) {
		t.Fatalf("new name: %v", err)
	}

	if _, err := s.DeleteTeam(ctx, "t", "direct"); !errors.Is(err, ErrTeamName) {
		t.Fatalf("delete: %v", err)
	}

	if err := s.AddTeamSeat(ctx, "t", "direct", "m", nil); !errors.Is(err, ErrTeamName) {
		t.Fatalf("add: %v", err)
	}

	if err := s.UpsertTeamGrant(ctx, "t", "direct", "pins", cluster.GrantRead, nil, false, nil); !errors.Is(err, ErrTeamName) {
		t.Fatalf("grant: %v", err)
	}
}

func TestTeamWriteFaults(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		hook.queryContains = "INSERT INTO statefs_team"
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "create team") {
			t.Fatal(err)
		}
	})

	t.Run("rename", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.execContains = "UPDATE statefs_team SET name"
		if err := f.store.RenameTeam(f.ctx, tn, "reviewers", "editors"); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "rename team") {
			t.Fatal(err)
		}
	})

	t.Run("delete", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.execContains = "DELETE FROM statefs_team WHERE"
		deleted, err := f.store.DeleteTeam(f.ctx, tn, "reviewers")
		if deleted || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete team") {
			t.Fatalf("deleted=%v err=%v", deleted, err)
		}
	})

	t.Run("add seat", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, m := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.queryContains = "INSERT INTO statefs_team_member"
		if err := f.store.AddTeamSeat(f.ctx, tn, "reviewers", m.ID, nil); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "add team seat") {
			t.Fatal(err)
		}
	})

	t.Run("remove seat lookup", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, m := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.queryContains = "SELECT id::text FROM statefs_team"
		removed, err := f.store.RemoveTeamSeat(f.ctx, tn, "reviewers", m.ID)
		if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "remove team seat") {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("remove seat delete", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, m := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		if err := f.store.AddTeamSeat(f.ctx, tn, "reviewers", m.ID, nil); err != nil {
			t.Fatal(err)
		}

		hook.execContains = "DELETE FROM statefs_team_member"
		removed, err := f.store.RemoveTeamSeat(f.ctx, tn, "reviewers", m.ID)
		if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "remove team seat") {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("grant pin", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.queryContains = "FOR SHARE"
		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "team grant") {
			t.Fatal(err)
		}
	})

	t.Run("grant insert", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.execContains = "INSERT INTO statefs_team_grant"
		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "team grant") {
			t.Fatal(err)
		}
	})

	t.Run("grant commit", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.failCommit = true
		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); !errors.Is(err, errFault) {
			t.Fatal(err)
		}

		hook.failCommit = false
		listed, err := f.store.ListTeams(f.ctx, tn, "")
		if err != nil || len(listed) != 1 || len(listed[0].Grants) != 0 {
			t.Fatalf("grant survived a failed commit: %+v %v", listed, err)
		}
	})

	t.Run("delete grant lookup", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.queryContains = "SELECT id::text FROM statefs_team"
		removed, err := f.store.DeleteTeamGrant(f.ctx, tn, "reviewers", "pins")
		if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete team grant") {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("delete grant", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); err != nil {
			t.Fatal(err)
		}

		hook.execContains = "DELETE FROM statefs_team_grant"
		removed, err := f.store.DeleteTeamGrant(f.ctx, tn, "reviewers", "pins")
		if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete team grant") {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("list", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		hook.queryContains = "FROM statefs_team t"
		if _, err := f.store.ListTeams(f.ctx, tn, ""); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "list teams") {
			t.Fatal(err)
		}
	})

	t.Run("list scan", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.scanContains = "FROM statefs_team t"
		hook.scanCol = 1
		hook.scanVal = "not-a-time"
		listed, err := f.store.ListTeams(f.ctx, tn, "")
		if err == nil || listed != nil || !strings.Contains(err.Error(), "list teams") {
			t.Fatalf("list=%v err=%v", listed, err)
		}
	})

	t.Run("names", func(t *testing.T) {
		hook := &faultHook{}
		f, _, m := faultWorld(t, hook)
		hook.queryContains = "FROM statefs_team_member tm"
		if _, err := f.store.TeamGrantNames(f.ctx, m.ID, "pins"); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "team grant names") {
			t.Fatal(err)
		}
	})

	t.Run("create check", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		hook.queryContains = "INSERT INTO statefs_team"
		hook.forced = &pq.Error{Code: "23514"}
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); !errors.Is(err, ErrTeamName) {
			t.Fatal(err)
		}
	})

	t.Run("rename check", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		hook.execContains = "UPDATE statefs_team SET name"
		hook.forced = &pq.Error{Code: "23514"}
		if err := f.store.RenameTeam(f.ctx, tn, "reviewers", "editors"); !errors.Is(err, ErrTeamName) {
			t.Fatal(err)
		}
	})

	t.Run("rename missing", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if err := f.store.RenameTeam(f.ctx, tn, "missing", "editors"); !errors.Is(err, ErrTeamNotFound) {
			t.Fatal(err)
		}
	})

	t.Run("remove missing team", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, m := faultWorld(t, hook)
		removed, err := f.store.RemoveTeamSeat(f.ctx, tn, "missing", m.ID)
		if removed || !errors.Is(err, ErrTeamNotFound) {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("delete grant missing team", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		removed, err := f.store.DeleteTeamGrant(f.ctx, tn, "missing", "pins")
		if removed || !errors.Is(err, ErrTeamNotFound) {
			t.Fatalf("removed=%v err=%v", removed, err)
		}
	})

	t.Run("grant begin", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.failBegin = true
		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); !errors.Is(err, errFault) || !strings.Contains(err.Error(), "team grant") {
			t.Fatal(err)
		}
	})

	t.Run("list seats", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.scanContains = "FROM statefs_team t"
		hook.scanCol = 2
		hook.scanVal = "not-json"
		if _, err := f.store.ListTeams(f.ctx, tn, ""); err == nil || !strings.Contains(err.Error(), "list teams") {
			t.Fatal(err)
		}
	})

	t.Run("list grants", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.scanContains = "FROM statefs_team t"
		hook.scanCol = 3
		hook.scanVal = "not-json"
		if _, err := f.store.ListTeams(f.ctx, tn, ""); err == nil || !strings.Contains(err.Error(), "list teams") {
			t.Fatal(err)
		}
	})

	t.Run("list nil kinds", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, _ := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		hook.scanContains = "FROM statefs_team t"
		hook.scanCol = 3
		hook.scanVal = `[{"namespace":"pins","access":"read"}]`
		listed, err := f.store.ListTeams(f.ctx, tn, "")
		if err != nil || len(listed) != 1 || len(listed[0].Grants) != 1 || listed[0].Grants[0].Kinds == nil {
			t.Fatalf("list=%+v err=%v", listed, err)
		}
	})

	t.Run("names scan", func(t *testing.T) {
		hook := &faultHook{}
		f, tn, m := faultWorld(t, hook)
		if _, err := f.store.CreateTeam(f.ctx, tn, "reviewers", nil); err != nil {
			t.Fatal(err)
		}

		if err := f.store.AddTeamSeat(f.ctx, tn, "reviewers", m.ID, nil); err != nil {
			t.Fatal(err)
		}

		if err := f.store.UpsertTeamGrant(f.ctx, tn, "reviewers", "pins", cluster.GrantRead, nil, false, nil); err != nil {
			t.Fatal(err)
		}

		hook.scanContains = "FROM statefs_team_member tm"
		hook.scanCol = 0
		hook.scanVal = notAString{}
		if _, err := f.store.TeamGrantNames(f.ctx, m.ID, "pins"); err == nil || !strings.Contains(err.Error(), "team grant names") {
			t.Fatal(err)
		}
	})
}
