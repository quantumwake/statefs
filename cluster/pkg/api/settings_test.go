package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestGroupSettingsRouteRequiresClusterToken: the settings-pull route
// (RFC-0018 §10) is a MEMBER route, gated the same way as register and
// heartbeat — the cluster token, never the operator's read/bearer plane.
func TestGroupSettingsRouteRequiresClusterToken(t *testing.T) {
	ts, _, _ := indexHarness(t)

	resp, err := http.Get(ts.URL + "/api/v1/cluster/groups/g/settings")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no cluster token: %d, want 401", resp.StatusCode)
	}

	resp = opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/settings", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("with cluster token: %d, want 200", resp.StatusCode)
	}

	resp = opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/no-such-group/settings", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown group: %d, want 404", resp.StatusCode)
	}
}

// TestGroupSettingsRouteAnswersSettingsOnly: the route's per-namespace
// entries carry exactly namespace, cordoned, durability, and indexes —
// no scope, tenant, or owner (RFC-0018 §10.6) — and the group's
// namespaces list is never null on the wire.
func TestGroupSettingsRouteAnswersSettingsOnly(t *testing.T) {
	ts, scopes, _ := indexHarness(t)
	scopes.nodeOf["ns-settings"] = "g"
	scopes.cordoned["ns-settings"] = true
	scopes.durability["ns-settings"] = "sync"
	scopes.indexes["ns-settings"] = []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user"}}

	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/settings", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("group settings: %d, want 200", resp.StatusCode)
	}

	var out map[string]any
	decode(t, resp, &out)

	namespaces, ok := out["namespaces"].([]any)
	if !ok || len(namespaces) != 1 {
		t.Fatalf("namespaces = %+v, want one entry", out["namespaces"])
	}

	entry, ok := namespaces[0].(map[string]any)
	if !ok {
		t.Fatalf("namespace entry is not an object: %+v", namespaces[0])
	}

	wantKeys := map[string]bool{"namespace": true, "cordoned": true, "durability": true, "indexes": true}
	if len(entry) != len(wantKeys) {
		t.Fatalf("namespace entry keys = %+v, want exactly %v", entry, wantKeys)
	}

	for key := range entry {
		if !wantKeys[key] {
			t.Errorf("namespace entry carries unexpected key %q", key)
		}
	}

	if entry["namespace"] != "ns-settings" || entry["cordoned"] != true || entry["durability"] != "sync" {
		t.Fatalf("namespace entry = %+v, want ns-settings/cordoned/sync", entry)
	}
}

// TestGroupSettingsRouteEmptyGroupAnswersEmptyList: a registered group with
// no pins answers an empty namespaces list, never null, so a member never
// special-cases the wire shape.
func TestGroupSettingsRouteEmptyGroupAnswersEmptyList(t *testing.T) {
	ts, _, _ := indexHarness(t)

	if body := rawBody(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/settings", "")); !strings.Contains(body, `"namespaces":[]`) {
		t.Fatalf(`group with no pins must answer "namespaces":[], got %s`, body)
	}
}

// TestGroupSettingsRouteKeepsIndexesThreeStates: the pull's wire shape
// must carry the record's three index states apart (RFC-0018 §10.9.2) —
// `null` for a namespace that never declared, `[]` for one that declared
// and then dropped, a list for one that declares. The member reads the
// first two the same way, but the directory must not collapse them here:
// an omitempty or a nil-to-empty normalisation on the entry would, and
// only a raw-body assertion catches it.
func TestGroupSettingsRouteKeepsIndexesThreeStates(t *testing.T) {
	ts, scopes, _ := indexHarness(t)

	scopes.nodeOf["ns-dropped"] = "g"
	scopes.durability["ns-dropped"] = "async"
	scopes.indexes["ns-dropped"] = []cluster.IndexDefinition{} // declared, then dropped

	scopes.nodeOf["ns-never"] = "g"
	scopes.durability["ns-never"] = "async"
	// ns-never is deliberately absent from scopes.indexes: never declared.

	body := rawBody(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/settings", ""))

	if !strings.Contains(body, `{"namespace":"ns-dropped","cordoned":false,"durability":"async","indexes":[]}`) {
		t.Errorf("a dropped declaration must be [] on the wire, got %s", body)
	}

	if !strings.Contains(body, `{"namespace":"ns-never","cordoned":false,"durability":"async","indexes":null}`) {
		t.Errorf("a namespace that never declared must be null on the wire, got %s", body)
	}
}
