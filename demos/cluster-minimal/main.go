// Command cluster-minimal is the SMALLEST useful statefs member — the code
// half of the setup guide (docs/cluster/GETTING-STARTED.md).
//
// It connects to a running directory service, joins a group as one member,
// and then does exactly two things forever:
//
//   - tries to append one row per second (the node's door decides whether
//     this member may accept it — if not, the error says who can)
//   - prints one status line per second so you can watch the member's
//     role, door, term, lease, and row count change live
//
// Run several of these with different -id values and the same -group to
// get a real replicated group. Kill the leader and watch another take
// over. That's the whole demo.
//
//	go run ./cluster-minimal -directory http://localhost:8090 -group demo -id member-1
//	go run ./cluster-minimal -directory http://localhost:8090 -group demo -id member-2
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

func main() {
	directoryURL := flag.String("directory", "http://localhost:8090", "directory service URL")
	group := flag.String("group", "demo", "replication group to join")
	id := flag.String("id", "member-1", "this member's unique id")
	dataDir := flag.String("data", "", "data directory (default: a temp dir)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// 1. Storage: a statefs engine with the write-ahead log on (group
	//    members keep unshipped history for their followers).
	if *dataDir == "" {
		*dataDir, _ = os.MkdirTemp("", "statefs-minimal-"+*id+"-*")
	}

	engineConfig := engine.DefaultConfig()
	engineConfig.LocalPath = filepath.Join(*dataDir, "blocks")
	engineConfig.ManifestPath = filepath.Join(*dataDir, "statefs.db")
	engineConfig.WALEnabled = true
	engineConfig.WALRetainUnacked = true

	eng, err := engine.NewEngine(engineConfig, logger)
	if err != nil {
		fail("engine", err)
	}

	defer eng.Close()

	// 2. The member: engine + directory client in, everything else handled.
	member, err := node.New(node.Config{
		GroupID:    *group,
		InstanceID: *id,
		BaseURL:    "http://localhost:0", // where YOUR app would serve; unused here
		Engine:     eng,
		Directory:  directory.New(*directoryURL, "", nil),

		// Recovery choices (both optional):
		// discard forked rows and rebuild from the leader if we ever
		// diverge; no bootstrapper, so a from-scratch member waits for the
		// feed (fine while groups are young — see the P10 docs).
		Reconcile: node.DiscardRebuild{Engine: eng},
	})
	if err != nil {
		fail("node", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := member.Start(ctx); err != nil {
		fail("start (is the directory running?)", err)
	}

	defer member.Close()
	fmt.Printf("joined group %q as %q — ctrl-c to leave\n", *group, *id)

	// 3. Live: one append attempt and one status line per second.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for rowNumber := 0; ; rowNumber++ {
		select {
		case <-ctx.Done():
			fmt.Println("\nleaving")
			return
		case <-tick.C:
		}

		wrote := "-"
		_, err := member.Append(ctx, "events", []types.Record{{"n": int64(rowNumber), "from": *id}})
		switch {
		case err == nil:
			wrote = "wrote 1 row"
		default:
			var refusal *node.RefusalError
			if errors.As(err, &refusal) && refusal.Refusal.Target != nil {
				wrote = "refused -> leader is " + refusal.Refusal.Target.Instance
			} else {
				wrote = "refused -> ask the directory"
			}
		}

		head, _ := eng.Head(ctx, "events")
		status := member.Status()
		fmt.Printf("[%s] %-8s door=%-11s term=%d rows=%d lease=%4.1fs  %s\n",
			*id, status.Role, status.Door, status.Term, head,
			max(0, status.LeaseRemaining.Seconds()), wrote)
	}
}

func fail(what string, err error) {
	fmt.Fprintf(os.Stderr, "cluster-minimal: %s: %v\n", what, err)
	os.Exit(1)
}
