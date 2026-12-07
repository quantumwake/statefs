// The rejoin gate's ports (P5 step 6): what a member does when its history
// disagrees with the timeline it is joining. The gate itself (loops.go)
// decides WHEN; these ports decide HOW — so the engine-side mechanics
// (suffix truncation, block-fetch bootstrap) can land independently
// without touching the node's control flow.
package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/engine"
)

// Reconciler resolves a FORKED SUFFIX: this member holds rows at positions
// [fork, head) that the timeline it is joining never adopted (RFC-0003).
// Discard is ONE policy, not THE policy (2026-07-23, user): implementations
// choose — truncate-to-fork with the suffix archived (discard=archive, the
// RFC default, pending engine truncate), a future merge/append reconciler
// that folds the suffix back into the new timeline (RFC-0003 Option 2), or
// anything the consumer's semantics allow. Config.Reconcile nil takes the
// DEFAULT: ArchiveTruncate (below) — non-destructive by construction (the
// suffix is quarantined on disk, never deleted), which is what makes a
// default acceptable at all. The old nil-means-stall posture guarded
// against silent data destruction; archiving destroys nothing.
type Reconciler interface {
	// Reconcile resolves the fork: this member holds [fork, head) that the
	// timeline adopted at `term` never accepted.
	Reconcile(ctx context.Context, namespace string, term, fork, head int64) error
}

// Bootstrapper re-seeds this member when its position is below the leader's
// retained WAL (the feed only has the tail; the past must come from blocks
// — P10). Config.Bootstrap nil takes the default, BlockBootstrap
// (bootstrap.go): sealed block files fetched verbatim over the leader's
// feed endpoint.
type Bootstrapper interface {
	Bootstrap(ctx context.Context, primary cluster.Instance) error
}

// ErrForkedNoReconciler is the loud stall: a forked suffix was detected and
// no Reconciler is configured.
var ErrForkedNoReconciler = errors.New("node: forked suffix detected and no Reconciler configured — refusing to follow")

// ArchiveTruncate is the DEFAULT Reconciler (RFC-0003 `discard=archive`):
// the engine cuts the namespace back to the fork and quarantines the
// orphaned suffix under `<ns>/forked/term-<t>/` — prefix untouched, the
// feed streams the adopted rows forward from the fork, and the archived
// rows stay readable on disk for applications that want them back. Deep
// forks (below the sealed watermark) archive the whole namespace before
// the re-seed — still nothing destroyed.
type ArchiveTruncate struct {
	Engine *engine.Engine
}

// Reconcile implements the archive policy.
func (a ArchiveTruncate) Reconcile(ctx context.Context, namespace string, term, fork, head int64) error {
	rep, err := a.Engine.TruncateToFork(ctx, namespace, fork, fmt.Sprintf("term-%d", term))
	if err != nil {
		return fmt.Errorf("archive-truncate %s (term %d, fork %d, head %d): %w", namespace, term, fork, head, err)
	}

	if rep != nil && rep.Mode == "namespace" {
		// Deep fork: the whole namespace went to quarantine; the follow
		// loop re-seeds it from the group (bootstrap/feed).
		return nil
	}

	return nil
}

// DiscardRebuild is the v1 DEGENERATE Reconciler: it drops the ENTIRE
// namespace (not just the suffix) and lets the feed — or the Bootstrapper —
// re-seed it from the new timeline. Honest about its bluntness: the forked
// suffix is destroyed, not archived (RFC-0003's discard=archive arrives
// with engine truncate), and the namespace re-transfers in full. Correct
// wherever a replica's data is fully reconstructible from its leader —
// which is every statefs group member. Opt-in by construction: data
// destruction is the consumer's choice, never a default.
type DiscardRebuild struct {
	Engine *engine.Engine
}

// Reconcile implements the discard-everything policy.
func (d DiscardRebuild) Reconcile(ctx context.Context, namespace string, term, fork, head int64) error {
	if err := d.Engine.DeleteNamespace(ctx, namespace); err != nil {
		return fmt.Errorf("discard-rebuild %s (fork %d, head %d): %w", namespace, fork, head, err)
	}

	return nil
}
