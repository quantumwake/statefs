// The member-side settings PULL (RFC-0018 §10,
// docs/rfcs/cluster/RFC-0018-index-read-surface-and-query-path.md): the
// ONE setters/readers surface for a namespace's write freeze and
// durability floor, shared by the binary's push routes (/admin/cordon,
// /admin/durability) and by the pull below, plus the pull's own
// goroutine and its apply path (cordon, floor, index declaration).
//
// The push fan-out (cluster/pkg/api) stays the fast path; this file is
// what makes a missed push, or a member returning with stale on-disk
// state, converge on its own within one heartbeat interval plus the
// time to apply. It never touches role, door, term, or the follower —
// settings are member-local state, not leadership state, and settingsLoop
// is not the conductor.
package node

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/index"
)

// settingsReport is the settings loop's most recent outcome, read back
// by Status under settingsMu.
type settingsReport struct {
	Version    int64
	Namespaces int
	Refused    int
	Error      string
	At         time.Time
}

// SetCordon sets or clears a namespace's write freeze. This is the ONE
// path both the push route (POST /admin/cordon/{ns}) and the settings
// pull use to record it (RFC-0018 §10.9.3) — Cordoned answers whichever
// last set it.
//
//	namespace the namespace to freeze or thaw.
//	cordoned  true freezes new appends; false thaws.
func (n *Node) SetCordon(namespace string, cordoned bool) {
	if cordoned {
		n.cordoned.Store(namespace, struct{}{})
		return
	}

	n.cordoned.Delete(namespace)

	// Lifting the cordon also lifts a transfer's engine freeze (RFC-0036):
	// the freeze (SealTail) is the in-memory twin of the cordon.
	n.eng.Unfreeze(namespace)
}

// Cordoned reports whether namespace's write freeze is currently set.
func (n *Node) Cordoned(namespace string) bool {
	_, frozen := n.cordoned.Load(namespace)
	return frozen
}

// SetDurability sets or clears a namespace's durability floor. mode
// "sync" sets the floor; anything else clears it — the same rule
// POST /admin/durability/{ns} applies today. This is the ONE path both
// that push route and the settings pull use to record it.
//
//	namespace the namespace whose floor is being set.
//	mode      "sync" sets the floor; any other value clears it.
func (n *Node) SetDurability(namespace, mode string) {
	if mode == "sync" {
		n.syncFloor.Store(namespace, struct{}{})
		return
	}

	n.syncFloor.Delete(namespace)
}

// SyncFloor reports whether namespace's durability floor is currently
// forced to sync.
func (n *Node) SyncFloor(namespace string) bool {
	_, floored := n.syncFloor.Load(namespace)
	return floored
}

// SetCORSOrigins records the CORS allowlists the directory's settings
// pull handed down (RFC-0019 §15.5, D-A9, amended 2026-09-13): union is
// every live application's own list plus the operator's; byTenant maps
// a tenant's slug to the narrower list of the application that created
// it. applySettings is this method's ONE writer, exactly as it is for
// cordon and durability (SetCordon, SetDurability, above) — the member
// grows no env knob of its own; an application manages its list through
// its own cluster seat instead. Both fields are set together, under one
// lock, so a reader never sees a fresh union paired with a stale
// byTenant or vice versa.
func (n *Node) SetCORSOrigins(union []string, byTenant map[string][]string) {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	n.corsOrigins = union
	n.originsByTenant = byTenant
}

// CORSOrigins answers the CORS union currently in force, read by the
// CORS middleware (cors.go) on every request. Empty — the zero value, a
// member that has not yet pulled, and a member running without a
// directory all answer empty — means no Access-Control header on any
// response, which is the correct answer in every one of those cases.
func (n *Node) CORSOrigins() []string {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	return n.corsOrigins
}

// CORSOriginAllowedForTenant is D-A9's amended "tighter check" (RFC-0019
// §15.5): origin must be on the union (as ever), AND, when tenantSlug
// names a tenant an application created, origin must be in THAT
// application's own list (or the operator's — already folded into
// originsByTenant's value by the settings pull, see
// Server.applicationCORSSettings). A tenant absent from originsByTenant
// — one no application created, so nobody owns a narrower answer for it
// — falls back to the union alone; a tenant an application DID create is
// always present, even when that application registered no origin of its
// own, in which case only the operator's own list reaches it. Matching is
// exact, the same way the middleware matches (originAllowed, cors.go), so
// the preflight and this check can never disagree about one origin.
//
// An empty origin (no Origin header — not a browser call) always passes;
// nothing here is a substitute for the ticket verifier, which still runs
// regardless.
func (n *Node) CORSOriginAllowedForTenant(tenantSlug, origin string) bool {
	if origin == "" {
		return true
	}

	n.settingsMu.Lock()
	union := n.corsOrigins
	narrowed, hasTenant := n.originsByTenant[tenantSlug]
	n.settingsMu.Unlock()

	if len(union) == 0 {
		return true
	}

	if !originAllowed(union, origin) {
		return false
	}

	if !hasTenant {
		return true
	}

	return originAllowed(narrowed, origin)
}

// kickSettings requests a settings pull without blocking: a pending
// kick already waiting for settingsLoop is enough (coalescing), so a
// kick before the loop has started, or while a pull is in flight, is
// never lost and never doubles up.
func (n *Node) kickSettings() {
	select {
	case n.settingsKick <- struct{}{}:
	default:
	}
}

// settingsLoop runs until ctx is done, pulling and applying this node's
// group settings on every kick (register and a heartbeat ack whose
// version moved — RFC-0018 §10.9.3). A failed pull is logged at warn
// and NOT retried on a timer: the next heartbeat ack whose version
// still differs kicks again, which is the cadence the RFC specifies
// (I-6 — this goroutine never blocks the heartbeat).
func (n *Node) settingsLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return

		case <-n.settingsKick:
			n.runSettingsPull(ctx)
		}
	}
}

// runSettingsPull performs one pull attempt and reacts to its outcome.
// An older directory with no settings route (S8) is logged once per
// registration and answered by claiming the last-seen version as
// applied, so the mismatch stops re-kicking every heartbeat. Either
// failure is recorded for Status; neither is retried on a timer.
func (n *Node) runSettingsPull(ctx context.Context) {
	err := n.pullSettings(ctx)
	if err == nil {
		return
	}

	n.recordSettingsFailure(err)
	if !errors.Is(err, directory.ErrNotFound) {
		n.log.Warn("settings pull failed", "error", err)
		return
	}

	if n.settingsNotFoundLogged.CompareAndSwap(false, true) {
		n.log.Warn("settings pull: directory has no settings route (older directory?) — not retrying until re-registration", "error", err)
	}

	// Claim the version the last ack carried: the pull cannot be answered
	// at all, so re-kicking on every ack would only repeat the log line.
	n.settingsApplied.Store(n.settingsSeen.Load())
}

// pullSettings fetches this node's group settings, applies them, and
// records the version as applied. Logged at info: the version, the
// namespace count, and how many were refused (S4).
func (n *Node) pullSettings(ctx context.Context) error {
	settings, err := n.dir.GroupSettings(ctx, n.cfg.GroupID)
	if err != nil {
		return fmt.Errorf("pull settings: %w", err)
	}

	refused := n.applySettings(ctx, settings)
	n.settingsApplied.Store(settings.SettingsVersion)
	n.recordSettingsReport(settings.SettingsVersion, len(settings.Namespaces), refused)
	n.log.Info("settings pulled", "version", settings.SettingsVersion,
		"namespaces", len(settings.Namespaces), "refused", refused)
	return nil
}

// applySettings applies the pending deletes settings lists (RFC-0029),
// then every namespace settings carries, in order, plus the one
// installation-wide setting the pull also carries: the CORS origin
// allowlist (RFC-0019 §15.5, D-A9), applied unconditionally (never
// "refused" — there is nothing about it a namespace apply can reject).
// A per-namespace failure is logged with its reason and counted; it
// never aborts the pass (S4) — refused is how many were skipped.
func (n *Node) applySettings(ctx context.Context, settings cluster.GroupSettings) (refused int) {
	// Pending deletes first (RFC-0029 C3 step 3): a namespace the owner
	// deleted is gone before any setting is applied to it.
	n.applyPendingDeletes(ctx, settings.Deleted)

	n.SetCORSOrigins(settings.CORSOrigins, settings.OriginsByTenant)

	for _, namespaceSettings := range settings.Namespaces {
		if err := n.applyNamespaceSettings(ctx, namespaceSettings); err != nil {
			n.log.Warn("settings pull: namespace refused", "namespace", namespaceSettings.Namespace, "error", err)
			refused++
		}
	}

	return refused
}

// applyNamespaceSettings applies one namespace's cordon, durability
// floor, and index declaration, cordon first — a namespace about to be
// frozen is never left briefly reconcilable through the index write
// path first.
func (n *Node) applyNamespaceSettings(ctx context.Context, settings cluster.NamespaceSettings) error {
	n.SetCordon(settings.Namespace, settings.Cordoned)
	n.SetDurability(settings.Namespace, settings.Durability)
	return n.reconcileIndexes(ctx, settings.Namespace, settings.Indexes)
}

// reconcileIndexes calls engine.SetIndexes only when declared differs
// from what the namespace already has (I-5): SetIndexes closes and
// reopens the maintainer, so an unchanged declaration must never reach
// it. It never touches a namespace the pull does not name (I-4).
//
//	namespace the namespace whose declaration is being reconciled.
//	declared  the wire declaration to apply.
func (n *Node) reconcileIndexes(ctx context.Context, namespace string, declared []cluster.IndexDefinition) error {
	definitions := indexDefinitionsFromWire(declared)

	current, err := n.eng.IndexDefinitions(namespace)
	if err != nil {
		return fmt.Errorf("read index declaration of %s: %w", namespace, err)
	}

	if sameIndexDefinitions(current, definitions) {
		return nil
	}

	if err := n.eng.SetIndexes(ctx, namespace, definitions); err != nil {
		return fmt.Errorf("declare %d index(es) on %s: %w", len(definitions), namespace, err)
	}

	return nil
}

// indexDefinitionsFromWire converts a wire declaration to the engine's
// index.Definition, field by field. A nil or empty declaration both
// answer nil, matching engine.IndexDefinitions' "declares nothing".
func indexDefinitionsFromWire(declared []cluster.IndexDefinition) []index.Definition {
	if len(declared) == 0 {
		return nil
	}

	definitions := make([]index.Definition, len(declared))
	for i, wire := range declared {
		definitions[i] = index.Definition{
			Name: wire.Name, Type: wire.Type, Column: wire.Column,
			Dimensions: wire.Dimensions, Metric: wire.Metric, Model: wire.Model,
			Generation: wire.Generation,
		}
	}

	return definitions
}

// sameIndexDefinitions reports whether a and b declare the same indexes
// in the same order, field by field. A nil slice and an empty slice
// compare equal — both mean "declares nothing".
func sameIndexDefinitions(a, b []index.Definition) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

// recordSettingsReport stores a successful pull's outcome under a lock,
// read back by Status.
func (n *Node) recordSettingsReport(version int64, namespaces, refused int) {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	n.settingsReport = settingsReport{Version: version, Namespaces: namespaces, Refused: refused, At: time.Now()}
}

// recordSettingsFailure records a failed pull's error under a lock,
// leaving the last successful counts in place.
func (n *Node) recordSettingsFailure(err error) {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	n.settingsReport.Error = err.Error()
	n.settingsReport.At = time.Now()
}

// settingsStatus answers the settings loop's last recorded outcome.
func (n *Node) settingsStatus() settingsReport {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	return n.settingsReport
}
