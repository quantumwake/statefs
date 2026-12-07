package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestRepinBumpsBothGroupsSettingsVersion pins DB-2: moving a namespace
// bumps the settings_version of the group it leaves AND the group it
// joins, in the same statement as the pin, so both groups' members
// re-pull settings. A first pin bumps the new group alone.
func TestRepinBumpsBothGroupsSettingsVersion(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	a, b, ns := "db2-a-"+run, "db2-b-"+run, "db2-ns-"+run
	for _, id := range []string{a, b} {
		if err := s.Register(ctx, cluster.Node{ID: id, BaseURL: "http://" + id}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}
	version := func(id string) int64 {
		t.Helper()
		v, _, err := s.NamespaceSettingsByNode(ctx, id)
		if err != nil {
			t.Fatalf("settings of %s: %v", id, err)
		}
		return v
	}

	a0, b0 := version(a), version(b)
	if err := s.Repin(ctx, ns, a); err != nil { // first pin: no old group
		t.Fatal(err)
	}
	if version(a) != a0+1 || version(b) != b0 {
		t.Fatalf("first pin: a %d→%d, b %d→%d; want a +1, b unchanged", a0, version(a), b0, version(b))
	}

	a1, b1 := version(a), version(b)
	if err := s.Repin(ctx, ns, b); err != nil { // the move
		t.Fatal(err)
	}
	if version(a) != a1+1 || version(b) != b1+1 {
		t.Fatalf("move a→b: a %d→%d, b %d→%d; want both +1 (the joined group never learns the namespace's settings otherwise)", a1, version(a), b1, version(b))
	}

	if _, settings, err := s.NamespaceSettingsByNode(ctx, b); err != nil || len(settings) == 0 {
		t.Fatalf("b's settings pull after the move: %d entries, err %v; want the moved namespace", len(settings), err)
	}
}
