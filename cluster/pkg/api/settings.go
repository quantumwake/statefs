// settings.go — the member-side settings PULL surface (RFC-0018 §10,
// docs/rfcs/cluster/RFC-0018-index-read-surface-and-query-path.md): a
// single route a member calls on registration and whenever a heartbeat
// ack's settings_version has moved past what it last applied, to learn
// every pinned namespace's cordon, durability, and index declaration
// without waiting for (or repairing) a push that missed it.
//
// This is a MEMBER route, not an operator or console one: it is gated by
// the cluster token (authorizeCluster) exactly like register and
// heartbeat, because the member already holds that credential, and it
// answers settings only — no scope, tenant, or owner (RFC-0018 §10.6).
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// handleGroupSettings: GET /api/v1/cluster/groups/{id}/settings — answers
// the group's current settings_version (read BEFORE the pin rows by the
// store, RFC-0018 §10.4 I-3) and, per namespace pinned to the group, its
// cordon, durability, and index declaration. An unregistered group is
// 404; a registered group with no pins answers an empty (never null)
// namespaces list, so a member never has to special-case the wire shape.
//
// RFC-0019 §15.5 (D-A9, amended 2026-09-13): the answer also carries the
// CORS origin allowlist — the UNION of every LIVE application's own
// list plus the operator's own configured one (applicationCORSSettings),
// regardless of which group asked, since the list is a cluster-wide
// fact, not a per-group one — and the reported version is the group's
// own PLUS the live settings epoch (§15.10, Store.SettingsEpoch), so an
// origin-list change ALONE (which moves no group's own settings_version)
// still reaches a member within one heartbeat.
func (s *Server) handleGroupSettings(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) || !s.scopesEnabled(w) {
		return
	}

	nodeID := r.PathValue("id")
	version, settings, err := s.scopes.NamespaceSettingsByNode(r.Context(), nodeID)
	if errors.Is(err, postgres.ErrGroupUnknown) {
		writeError(w, http.StatusNotFound, "unknown group")
		return
	}

	if err != nil {
		s.log.Error("group settings failed", "node_id", nodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "group settings failed")
		return
	}

	if settings == nil {
		settings = []cluster.NamespaceSettings{}
	}

	union, byTenant, epoch, err := s.applicationCORSSettings(r.Context())
	if err != nil {
		s.log.Error("application cors settings failed", "error", err)
		writeError(w, http.StatusInternalServerError, "group settings failed")
		return
	}

	// RFC-0029: the group's pending deletes, read AFTER the version above
	// (§6.4), signed fresh for this answer.
	deleted, err := s.signedPendingDeletes(r.Context(), nodeID)
	if err != nil {
		s.log.Error("group pending deletes failed", "node_id", nodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "group settings failed")
		return
	}

	writeJSON(w, http.StatusOK, cluster.GroupSettings{
		NodeID: nodeID, SettingsVersion: version + epoch,
		Namespaces: settings, CORSOrigins: union, OriginsByTenant: byTenant,
		Deleted: deleted,
	})
}

// applicationCORSSettings answers the settings pull's three cluster-wide
// CORS values, read FRESH every call (RFC-0019 §15.5, D-A9, amended):
// unlike the group's own settings_version, an application may change its
// origin list at any time, not only at directory restart, so there is no
// boot-time cache to serve here. Without the identity subsystem (no
// applications can exist) this answers the operator's own CORSOrigins
// alone, an empty per-tenant map, and epoch 0 — the pre-amendment
// fallback.
func (s *Server) applicationCORSSettings(ctx context.Context) (union []string, byTenant map[string][]string, epoch int64, err error) {
	operator := memberSafeOrigins(s.CORSOrigins)
	if s.identity == nil {
		return dedupOrigins(operator), map[string][]string{}, 0, nil
	}

	appUnion, appByTenant, err := s.identity.ApplicationOrigins(ctx)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("application origins: %w", err)
	}

	epoch, err = s.currentSettingsEpoch(ctx)
	if err != nil {
		return nil, nil, 0, err
	}

	union = dedupOrigins(append(append([]string(nil), operator...), appUnion...))
	byTenant = map[string][]string{}
	for slug, origins := range appByTenant {
		byTenant[slug] = dedupOrigins(append(append([]string(nil), origins...), operator...))
	}

	return union, byTenant, epoch, nil
}

// currentSettingsEpoch reads the live settings epoch (RFC-0019 §15.10),
// 0 when the identity subsystem is off (no application can exist to
// have bumped it). Shared by handleGroupSettings (via
// applicationCORSSettings) and the heartbeat ack (handleInstanceHeartbeat,
// groups.go) so both report exactly the same value from exactly the same
// read, per §15.10's own requirement.
func (s *Server) currentSettingsEpoch(ctx context.Context) (int64, error) {
	if s.identity == nil {
		return 0, nil
	}

	epoch, err := s.identity.SettingsEpoch(ctx)
	if err != nil {
		return 0, fmt.Errorf("settings epoch: %w", err)
	}

	return epoch, nil
}

// memberSafeOrigins drops the operator's literal "*" before its own
// list is folded into what members enforce. The wildcard is a directory
// dev opt-in for the consoles (Server.cors), and it must not travel:
// I-10 and RFC-0019 §15.10 both forbid a member reflecting an arbitrary
// origin, the member is the one on the DATA path, and a "*" that reached
// a member would also disagree with itself — the preflight would answer
// 204 while CORSOriginAllowedForTenant, which matches exactly, refused
// the very request it had just admitted. A dev rig that wants a browser
// at a member registers that origin on an application, like a deployed member.
func memberSafeOrigins(origins []string) []string {
	out := make([]string, 0, len(origins))
	for _, o := range origins {
		if o == "*" {
			continue
		}

		out = append(out, o)
	}

	return out
}

// dedupOrigins answers a stable, deduplicated, never-nil copy of
// origins, in first-seen order — the settings wire shape never carries a
// literal null for "no origins", and the union built from two lists
// (operator + every application) must not repeat an origin both name.
func dedupOrigins(origins []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(origins))
	for _, o := range origins {
		if o == "" || seen[o] {
			continue
		}

		seen[o] = true
		out = append(out, o)
	}

	return out
}
