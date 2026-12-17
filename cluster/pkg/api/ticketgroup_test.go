package api_test

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// RFC-0036 §4: each ticket names the node group that owns the namespace, so a
// member of another group can refuse it.
func TestTicketNamesTheOwnerGroup(t *testing.T) {
	w := newKindsWorld(t)
	for _, verbs := range []string{"read", "write", "read,write"} {
		payload, _ := mintKinds(t, w.ts, w.owner, "chat", verbs)
		if payload.Group == "" {
			t.Errorf("a %s ticket has no group", verbs)
		}
	}
}

// The group in the ticket is the group of the pin, over the real store, and
// the next ticket after a repin names the new group.
func TestTicketGroupFollowsThePin(t *testing.T) {
	r := newClassRig(t)
	ns := r.pin(r.a, "grouped", nil, nil, nil)
	if payload, _ := mintKinds(t, r.ts, r.token(r.alice), ns, "read"); payload.Group != r.group {
		t.Fatalf("group = %q, want %q", payload.Group, r.group)
	}

	ctx := context.Background()
	other := "other-g-" + r.run
	if err := r.store.Register(ctx, cluster.Node{ID: other, BaseURL: "http://" + other}); err != nil {
		t.Fatal(err)
	}

	if err := r.store.Repin(ctx, ns, other); err != nil {
		t.Fatal(err)
	}

	if payload, _ := mintKinds(t, r.ts, r.token(r.alice), ns, "read"); payload.Group != other {
		t.Fatalf("after the repin: group = %q, want %q", payload.Group, other)
	}
}
