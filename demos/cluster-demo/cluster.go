// cluster.go — building the demo cluster and managing member lifecycles:
// the embedded directory, launching a member (engine + node.Node), killing
// one (crash), reviving one (join from scratch), and the stand-in
// bootstrapper that fills a new member's past.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
)

func setup() (*Demo, func(), error) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()

	store, err := postgres.New(ctx, *dsn, postgres.Options{})
	if err != nil {
		return nil, nil, err
	}

	if err := store.Ping(ctx); err != nil {
		return nil, nil, err
	}

	if err := store.Migrate(ctx); err != nil {
		return nil, nil, err
	}

	// The whole directory runs in-process, exactly as a consumer would run
	// it — each piece built on its own line, then injected.

	// Placement strategy for brand-new namespaces (runs once, at birth).
	placement := cluster.NewConsistentHash(10)

	// The router: resolves a namespace to its owning node group.
	router := cluster.NewRouter(store, store, placement, quiet)

	// The directory's HTTP surface, with replication groups enabled and
	// localhost members allowed (dev posture).
	srv := api.New(router, store, store, "", quiet)
	srv = srv.WithInstances(store)
	srv.AllowPrivateNodes = true

	// Serve it on a local test listener.
	web := httptest.NewServer(srv.Handler())

	demo := &Demo{store: store, srv: srv, cli: directory.New(web.URL, "", nil), base: web.URL + "/api/v1/cluster"}
	demo.group = fmt.Sprintf("demo-node-%d-%d", os.Getpid(), time.Now().UnixNano())
	demo.actNote.Store("steady state: publishing through node.Append")

	names := []string{"p"}
	for i := 1; i <= *replicas; i++ {
		names = append(names, fmt.Sprintf("r%d", i))
	}

	for i, name := range names {
		member := &Member{name: name, idx: i, id: demo.group + "-" + name}
		if err := demo.launch(member); err != nil {
			return nil, nil, err
		}

		demo.members = append(demo.members, member)
	}

	// Give the group a first leader (the same CAS the reaper would use).
	if _, err := demo.cli.Promote(ctx, demo.group, demo.members[0].id, "demo: initial leader", nil); err != nil {
		return nil, nil, err
	}

	cleanup := func() {
		for _, member := range demo.members {
			member.mu.Lock()
			if member.alive {
				_ = member.n.Close()
				_ = member.eng.Close()
			}

			member.mu.Unlock()
		}

		web.Close()
		_ = store.Close()
	}

	return demo, cleanup, nil
}

// launch gives a member a fresh engine and a fresh node.Node — used at
// birth AND at revive (a returning member is a brand-new member: empty
// engine, same name; the bootstrapper fills in the past).
func (demo *Demo) launch(member *Member) error {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	dir, err := os.MkdirTemp("", "statefs-cdemo-"+member.name+"-*")
	if err != nil {
		return err
	}

	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.WALRetainUnacked = true
	cfg.MaxRowsPerFile = 500
	cfg.SegmentMaxAge = 0

	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		return err
	}

	memberNode, err := node.New(node.Config{
		GroupID: demo.group, InstanceID: member.id,
		BaseURL: fmt.Sprintf("http://10.9.9.%d:9000", member.idx+1),
		Engine:  eng, Directory: demo.cli,
		HeartbeatInterval: 500 * time.Millisecond,
		LeaseTTL:          deadTTL * 4 / 5, // patience shorter than the referee's credulity
		FollowPoll:        20 * time.Millisecond,
		Reconcile:         node.DiscardRebuild{Engine: eng},
		Bootstrap:         &standInBootstrap{demo: demo, target: member},
		Logger:            quiet,
	})
	if err != nil {
		_ = eng.Close()
		return err
	}

	if err := memberNode.Start(context.Background()); err != nil {
		_ = eng.Close()
		return err
	}

	member.mu.Lock()
	member.eng, member.n, member.alive = eng, memberNode, true
	member.mu.Unlock()
	return nil
}

// kill is the crash: the node is closed (heartbeats stop, feed transport
// dies, streams sever). The reaper does the rest.
func (demo *Demo) kill(member *Member) {
	member.mu.Lock()
	defer member.mu.Unlock()

	if !member.alive {
		return
	}

	member.alive = false
	_ = member.n.Close()
	_ = member.eng.Close()
	demo.srv.RecordEvent("warn", demo.group, "blackout", member.name+" killed")
}

// revive is JOIN FROM SCRATCH: a brand-new engine and node under the same
// name. History returns via the bootstrapper + the feed.
func (demo *Demo) revive(member *Member) {
	member.mu.Lock()
	dead := !member.alive
	member.mu.Unlock()

	if !dead {
		return
	}

	if err := demo.launch(member); err != nil {
		demo.srv.RecordEvent("error", demo.group, "rejoin", member.name+" relaunch failed: "+err.Error())
		return
	}

	demo.srv.RecordEvent("info", demo.group, "rejoin", member.name+" joined from scratch (empty engine)")
}

// snapshot returns a member's engine+node if alive (nil otherwise).
func (member *Member) snapshot() (*engine.Engine, *node.Node) {
	member.mu.Lock()
	defer member.mu.Unlock()

	if !member.alive {
		return nil, nil
	}

	return member.eng, member.n
}

// leader finds the member whose node currently believes it is primary.
func (demo *Demo) leader() *Member {
	for _, member := range demo.members {
		if _, memberNode := member.snapshot(); memberNode != nil && memberNode.Role() == node.RolePrimary && memberNode.Door() == door.Open {
			return member
		}
	}

	return nil
}

// ---------- the stand-in bootstrapper (P10 shape, in-process) ----------

// standInBootstrap fills a from-scratch member's past by reading the live
// primary's history and applying it through the replica path. In production
// this transfer comes from the sealed blocks (P10); the SHAPE is identical:
// land at a watermark, then let the feed take over.
type standInBootstrap struct {
	demo   *Demo
	target *Member
}

func (b *standInBootstrap) Bootstrap(ctx context.Context, primary cluster.Instance) error {
	var src *engine.Engine
	for _, member := range b.demo.members {
		if member.id == primary.ID {
			src, _ = member.snapshot()
		}
	}

	if src == nil {
		return fmt.Errorf("bootstrap: primary %s is not running here", primary.ID)
	}

	dst, _ := b.target.snapshot()
	if dst == nil {
		return fmt.Errorf("bootstrap: %s is not running", b.target.name)
	}

	var copied int64
	names, err := src.ListNamespaces(ctx)
	if err != nil {
		return err
	}

	for _, name := range names {
		srcHead, err := src.Head(ctx, name)
		if err != nil {
			return err
		}

		pos, err := dst.Head(ctx, name)
		if err != nil {
			return err
		}

		for pos < srcHead {
			rr, err := src.Read(ctx, name, pos, min(pos+512, srcHead))
			if err != nil || len(rr.Records) == 0 {
				return err
			}

			if _, err := dst.AppendAt(ctx, name, rr.Records, pos); err != nil {
				return err
			}

			pos += int64(len(rr.Records))
			copied += int64(len(rr.Records))
		}
	}

	b.demo.srv.RecordEvent("info", b.demo.group, "rejoin",
		fmt.Sprintf("%s bootstrapped %d rows from %s (P10 stand-in)", b.target.name, copied, primary.ID))
	return nil
}

// ---------- writer ----------

// writer publishes through node.Append and follows the door's answers: a
// redirect names the next stop, anything else means look at who leads now.
