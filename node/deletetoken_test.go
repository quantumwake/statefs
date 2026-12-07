package node

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/replication"
)

// deleteRightAfterTheCheck is a Skip whose check for "gone" passes and the
// pending delete then runs at once: the guard went up and DeleteNamespace
// ran just after the check (RFC-0029 C3 step 9's race). The work that
// follows must still be refused, so the delete token must be taken BEFORE
// the check, not when the install or the append starts.
func deleteRightAfterTheCheck(t *testing.T, e *engine.Engine) func(string) bool {
	return func(ns string) bool {
		if ns != "gone" {
			return false
		}

		if err := e.DeleteNamespace(context.Background(), ns); err != nil {
			t.Error(err)
		}

		return false
	}
}

// Bootstrap: the namespace a delete raced is not installed, the pass goes
// on without an error, and a namespace no delete touched is installed in
// full (ErrNamespaceDeleted never makes bootstrap skip one that was not
// deleted).
func TestBootstrapRefusesANamespaceDeletedAfterItsSkipCheck(t *testing.T) {
	_, addr := guardedLeader(t, 10)
	joiner := bootEngine(t, quietLogger())
	boot := &BlockBootstrap{Engine: joiner, Skip: deleteRightAfterTheCheck(t, joiner)}

	if err := boot.Bootstrap(context.Background(), cluster.Instance{ID: "leader", GRPCAddr: addr}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if head, _ := joiner.Head(context.Background(), "gone"); head != 0 {
		t.Fatalf("a namespace deleted after its skip check was installed (head %d)", head)
	}

	if names, _ := joiner.ListNamespaces(context.Background()); len(names) != 1 || names[0] != "keep" {
		t.Fatalf("namespaces = %v, want [keep]", names)
	}

	if head, _ := joiner.Head(context.Background(), "keep"); head != 10 {
		t.Fatalf("keep head = %d, want 10 (installed in full)", head)
	}

	// A later pass with no delete in its way installs "gone" again: the
	// refusal was for that pass only (a token taken after the delete
	// commits).
	boot.Skip = nil
	if err := boot.Bootstrap(context.Background(), cluster.Instance{ID: "leader", GRPCAddr: addr}); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}

	if head, _ := joiner.Head(context.Background(), "gone"); head != 10 {
		t.Fatalf("gone head after an unraced pass = %d, want 10", head)
	}
}

// The follow loop: a batch whose skip check passed just before the delete
// never reopens the namespace at position 0. Run is driven directly so the
// checks are, in order: Run's own (passes), the first batch's (passes, and
// the delete runs right after it), then Run's on reconnect (the guard is
// up now).
func TestFollowRefusesANamespaceDeletedAfterItsSkipCheck(t *testing.T) {
	_, addr := guardedLeader(t, 5)
	joiner := bootEngine(t, quietLogger())

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var checks atomic.Int32
	skip := func(ns string) bool {
		switch checks.Add(1) {
		case 1:
			return false
		case 2:
			if err := joiner.DeleteNamespace(context.Background(), ns); err != nil {
				t.Error(err)
			}

			return false
		}

		return true
	}

	cli := replication.NewFeedClient(conn, joiner, "joiner",
		replication.ClientOptions{Skip: skip, ReconnectBackoff: 10 * time.Millisecond}, quietLogger())
	go func() { _ = cli.Run(ctx, "gone") }()

	await(t, "the first batch was checked", 10*time.Second, func() bool { return checks.Load() >= 2 })
	time.Sleep(300 * time.Millisecond)
	if head, _ := joiner.Head(ctx, "gone"); head != 0 {
		t.Fatalf("the follow loop reopened a namespace deleted after its skip check (head %d)", head)
	}
}
