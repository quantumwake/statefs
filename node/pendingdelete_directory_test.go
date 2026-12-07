package node

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/types"
)

// newSignedRig is newRig with the directory's ticket signer and pending
// deletes on (RFC-0029 §10 step 2), so a teardown with a member down
// writes rows and the settings answer carries signed entries. It answers
// the rig and the verify key a member holds.
func newSignedRig(t *testing.T) (*rig, []byte) {
	t.Helper()

	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	router := cluster.NewRouter(store, store, cluster.NewConsistentHash(10), quiet)
	srv := api.New(router, store, store, "", quiet)
	srv = srv.WithInstances(store)
	srv = srv.WithScopes(store)
	srv = srv.WithIdentity(store, signer, 0)
	srv = srv.WithPendingDeletes(store)
	srv.AllowPrivateNodes = true

	web := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { web.Close(); _ = store.Close() })

	return &rig{t: t, store: store, cli: directory.New(web.URL, "", nil), dirURL: web.URL,
		group: "node-pd-" + time.Now().Format("150405.000000") + "-group"}, pub
}

// TestDirectoryPendingDeleteThroughTheRealMember is RFC-0029 end to end
// with nothing faked on either side: the directory (Postgres + the API
// with its ticket signer) deletes a namespace while the member is DEAD,
// so the delete becomes a pending row; the member then starts holding
// the namespace, pulls the directory's signed answer, verifies it with
// node's real check (ticket.VerifyPendingDelete over THIS group id),
// deletes the namespace, and confirms it on the heartbeat; the directory
// clears the row and quarantines the name. It proves the directory signs
// exactly the bytes and the group the member verifies.
func TestDirectoryPendingDeleteThroughTheRealMember(t *testing.T) {
	r, pub := newSignedRig(t)
	ctx := context.Background()
	instance := r.group + "-m"
	gone := fmt.Sprintf("pdx-gone-%d", time.Now().UnixNano())
	keep := gone + "-keep"

	if err := r.store.Register(ctx, cluster.Node{ID: r.group, BaseURL: "http://10.9.9.1:9000"}); err != nil {
		t.Fatal(err)
	}

	// The member as the directory last knew it: on the roster, DEAD.
	if err := r.store.RegisterInstance(ctx, cluster.Instance{
		ID: instance, NodeID: r.group, BaseURL: "http://10.9.9.1:9000", Status: cluster.InstanceDead,
	}); err != nil {
		t.Fatal(err)
	}

	r.pinNamespace(gone)
	r.pinNamespace(keep)

	answer := clusterRequest(t, http.MethodDelete, r.dirURL+"/api/v1/cluster/namespaces/"+gone, nil)
	if answer["complete"] != false {
		t.Fatalf("delete answer %v, want complete=false with the member pending", answer)
	}

	owing, deleting, err := r.store.NamespaceDeleting(ctx, gone)
	if err != nil || !deleting || len(owing) != 1 || owing[0] != instance {
		t.Fatalf("after the delete: owing=%v deleting=%v err=%v, want a row for %s", owing, deleting, err, instance)
	}

	// The member returns, still holding both namespaces.
	member := r.member("m", func(cfg *Config) {
		cfg.PendingDeleteKey = pub
		for _, name := range []string{gone, keep} {
			if _, err := cfg.Engine.Append(ctx, name, []types.Record{{"i": int64(1)}}); err != nil {
				t.Fatal(err)
			}
		}
	})

	await(t, "the directory clears the member's confirmed row", 15*time.Second, func() bool {
		owing, _, err := r.store.NamespaceDeleting(ctx, gone)
		return err == nil && len(owing) == 0
	})

	if hasNamespace(t, member, gone) || !hasNamespace(t, member, keep) {
		t.Fatal("the member must have deleted the listed namespace and only it")
	}

	if _, deleting, _ := r.store.NamespaceDeleting(ctx, gone); !deleting {
		t.Fatal("the name must stay quarantined after its last row cleared (I-6)")
	}
}
