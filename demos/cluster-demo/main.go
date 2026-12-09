// Command cluster-demo is the LIVE proof that node.Node is the whole story.
//
// Earlier versions of this demo hand-rolled everything a member needs:
// follower loops, a directory watcher, feed serving, drain logic, redirect
// handling. All of that is DELETED now — each member here is just an engine
// plus a node.Node, and the demo only does what a real application would
// do: run the directory, write through the door, draw the dashboard, and
// pull the levers.
//
// What plays out (default 60s; extend with -run):
//
//	act 1  SWITCHOVER — the primary hands leadership off politely.
//	       Zero rows lost, ever (the node drains before promoting).
//	act 2  BLACKOUT — the primary is killed mid-traffic. The reaper
//	       notices, a survivor is promoted, the writer follows the
//	       redirects. Rows acked-but-unshipped on the corpse are lost —
//	       that is the failover contract, and the demo says so.
//	act 3  JOIN FROM SCRATCH — the dead member returns as a BRAND NEW
//	       member: empty engine, same name. It bootstraps from the
//	       primary's history (a stand-in for P10 block transfer), catches
//	       up on the feed, and is promotable again.
//
// The run ends with a verification: every live member is read end to end —
// heads must match, rows must be in order, and the count is reconciled
// against what the writer actually got acknowledged.
//
// Keys (interactive runs): 1..N kill/revive a member, f switchover, q quit.
// Needs the compose postgres (cluster/) on :5566.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

const ns = "msgs"

var (
	plain    = flag.Bool("plain", false, "append frames instead of ANSI redraw")
	runFor   = flag.Duration("run", 60*time.Second, "how long the demo runs (acts at 1/4, 1/2 and 3/4)")
	replicas = flag.Int("replicas", 2, "replica count (plus one initial primary)")
	rate     = flag.Int("rate", 300, "published messages per second")
	dsn      = flag.String("dsn", "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable", "postgres DSN")
)

// Fast liveness so the failover act fits a demo window. The node's lease is
// derived from deadTTL (the pairing rule: give up before you can be replaced).
const (
	sweepEvery = 1 * time.Second
	suspectTTL = 3 * time.Second
	deadTTL    = 6 * time.Second
)

// member is one seat at the table: a name, an engine, and the node that
// runs it. When killed, node is Closed and alive is false; revive builds a
// brand-new engine + node under the same name (the join-from-scratch path).
type Member struct {
	name string
	idx  int
	id   string

	mu    sync.Mutex
	eng   *engine.Engine
	n     *node.Node
	alive bool
}

type Demo struct {
	group   string
	base    string // .../api/v1/cluster (for the events feed)
	store   *postgres.Store
	srv     *api.Server
	cli     *directory.Client
	members []*Member

	published atomic.Int64 // rows the writer got ACKED — the publish log
	actNote   atomic.Value // string

	interactive bool
}

func main() {
	flag.Parse()

	demo, cleanup, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cluster-demo:", err)
		fmt.Fprintln(os.Stderr, "hint: cd cluster && docker compose up -d postgres")
		os.Exit(1)
	}

	defer cleanup()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	var restore func()
	demo.interactive, restore = gameOn()
	defer restore()

	go demo.reapLoop(ctx)
	go demo.writer(ctx)
	go demo.actsLoop(ctx)
	go demo.keys(ctx, stop)

	renderDone := make(chan struct{})
	go demo.render(ctx, renderDone)

	select {
	case <-time.After(*runFor):
	case <-ctx.Done():
	}

	stop()
	<-renderDone
	demo.verify()
}

// ---------- setup ----------
