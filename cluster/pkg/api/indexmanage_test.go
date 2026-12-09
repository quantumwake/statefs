package api_test

// Tests for one-index-at-a-time management (indexmanage.go): add, drop
// and rebuild change exactly one entry of the stored declaration and push
// the result to the members; the columns route reads a live member,
// primary first. The permission side of every route is in
// TestPermissionMatrix.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestIndexAddDropRebuild walks one namespace through the three changes
// and checks the stored declaration and the body each member was sent.
func TestIndexAddDropRebuild(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-manage"}`))
	scopes.scopes["ns-manage"] = map[string]any{}

	var mu sync.Mutex
	var pushed []cluster.IndexDefinition
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Indexes []cluster.IndexDefinition `json:"indexes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		pushed = body.Indexes
		mu.Unlock()
	}))
	t.Cleanup(member.Close)
	instances.byGroup["g"] = []cluster.Instance{{ID: "m1", NodeID: "g", Status: cluster.InstanceActive, ControlURL: member.URL}}

	lastPush := func() []cluster.IndexDefinition {
		mu.Lock()
		defer mu.Unlock()
		return pushed
	}

	// Add two indexes, one at a time.
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes", `{"name":"by_user","type":"hash","column":"user"}`))
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes", `{"name":"by_seq","type":"btree","column":"seq","generation":9}`))
	if got := scopes.indexes["ns-manage"]; len(got) != 2 || got[0].Name != "by_user" || got[1].Name != "by_seq" || got[1].Generation != 0 {
		t.Fatalf("after two adds: %+v, want [by_user by_seq], generation 0", got)
	}

	if got := lastPush(); len(got) != 2 {
		t.Fatalf("member was sent %+v, want both indexes", got)
	}

	// The same name again is a conflict, not a silent replace.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes", `{"name":"by_user","type":"btree","column":"other"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("add of a declared name: %d, want 409", resp.StatusCode)
	}

	// An invalid definition is refused with the mirror's reason.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes", `{"name":"v","type":"vector","column":"e"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("vector without dimensions: %d, want 400", resp.StatusCode)
	}

	// Rebuild raises the generation of that index only.
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes/by_user/rebuild", ""))
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes/by_user/rebuild", ""))
	got := scopes.indexes["ns-manage"]
	if got[0].Generation != 2 || got[1].Generation != 0 {
		t.Fatalf("after two rebuilds of by_user: %+v", got)
	}

	if push := lastPush(); push[0].Generation != 2 {
		t.Fatalf("member was sent %+v, want by_user at generation 2", push)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/ns-manage/indexes/nope/rebuild", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("rebuild of an undeclared index: %d, want 404", resp.StatusCode)
	}

	// Drop removes exactly one.
	must(t, opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns-manage/indexes/by_user", ""))
	if got := scopes.indexes["ns-manage"]; len(got) != 1 || got[0].Name != "by_seq" {
		t.Fatalf("after drop: %+v, want [by_seq]", got)
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns-manage/indexes/by_user", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("drop of an undeclared index: %d, want 404", resp.StatusCode)
	}

	// Dropping the last one leaves the empty declaration, never null.
	must(t, opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns-manage/indexes/by_seq", ""))
	if got := scopes.indexes["ns-manage"]; got == nil || len(got) != 0 {
		t.Fatalf("after the last drop: %#v, want an empty, non-nil list", got)
	}
}

// TestIndexChangeOnUnknownNamespace: every change route answers 404 for a
// namespace with no pin.
func TestIndexChangeOnUnknownNamespace(t *testing.T) {
	ts, _, _ := indexHarness(t)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/cluster/namespaces/no-such/indexes", `{"name":"a","type":"hash","column":"a"}`},
		{http.MethodDelete, "/api/v1/cluster/namespaces/no-such/indexes/a", ""},
		{http.MethodPost, "/api/v1/cluster/namespaces/no-such/indexes/a/rebuild", ""},
	} {
		if resp := opCall(t, ts, tc.method, tc.path, tc.body); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
}

// TestNamespaceColumns asks the primary first, falls back to another live
// member when the primary fails, and answers 503 when nobody can.
func TestNamespaceColumns(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-cols"}`))
	scopes.scopes["ns-cols"] = map[string]any{}

	var asked []string
	schema := func(id string, status int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, id+" "+r.URL.Path)
			if status != http.StatusOK {
				http.Error(w, "down", status)
				return
			}

			_, _ = w.Write([]byte(`{"source":"block","columns":[{"name":"user","type":"string"},{"name":"seq","type":"int64"}]}`))
		}))
		t.Cleanup(server.Close)
		return server
	}

	primary := schema("primary", http.StatusInternalServerError)
	replica := schema("replica", http.StatusOK)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "r1", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive, ControlURL: replica.URL},
		{ID: "p1", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceActive, ControlURL: primary.URL},
	}

	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-cols/columns", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("columns: %d (%s)", resp.StatusCode, rawBody(t, resp))
	}

	var out struct {
		Namespace string `json:"namespace"`
		Source    string `json:"source"`
		Columns   []struct{ Name, Type string }
	}
	decode(t, resp, &out)
	if out.Namespace != "ns-cols" || out.Source != "block" || len(out.Columns) != 2 || out.Columns[0].Name != "user" {
		t.Fatalf("columns answer: %+v", out)
	}

	if len(asked) != 2 || asked[0] != "primary /admin/schema/ns-cols" || asked[1] != "replica /admin/schema/ns-cols" {
		t.Fatalf("members asked: %v, want the primary first, then the replica", asked)
	}

	instances.byGroup["g"] = []cluster.Instance{{ID: "p1", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceActive, ControlURL: primary.URL}}
	if resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-cols/columns", ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("columns with no member able to answer: %d, want 503", resp.StatusCode)
	}
}

// TestIndexDetailOlderDeclaration: right after a rebuild a member's last
// heartbeat still describes the index being replaced (epoch 1, while the
// declaration is now generation 1, epoch 2). The detail must not print
// that report as the rebuilt index's state; it says the member has not
// taken the newer declaration yet, and omits its numbers.
func TestIndexDetailOlderDeclaration(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-epoch"}`))
	scopes.scopes["ns-epoch"] = map[string]any{}
	scopes.nodeOf["ns-epoch"] = "g"
	scopes.indexes["ns-epoch"] = []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user", Generation: 1}}
	instances.byGroup["g"] = []cluster.Instance{
		reportingMember("old", cluster.RolePrimary, cluster.InstanceActive, "ns-epoch", map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 99, Epoch: 1}}),
		reportingMember("new", cluster.RoleReplica, cluster.InstanceActive, "ns-epoch", map[string]cluster.IndexState{"by_user": {State: "building", BuiltThrough: 9, Epoch: 2, Error: "disk full"}}),
	}

	var out struct {
		Indexes []struct {
			Generation int `json:"generation"`
			Members    []struct {
				InstanceID   string `json:"instance_id"`
				State        string `json:"state"`
				Reason       string `json:"reason"`
				BuiltThrough *int64 `json:"built_through"`
				Error        string `json:"error"`
			} `json:"members"`
		} `json:"indexes"`
	}
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-epoch/indexes", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail: %d", resp.StatusCode)
	}

	decode(t, resp, &out)
	if len(out.Indexes) != 1 || out.Indexes[0].Generation != 1 || len(out.Indexes[0].Members) != 2 {
		t.Fatalf("detail: %+v", out)
	}

	for _, m := range out.Indexes[0].Members {
		switch m.InstanceID {
		case "old":
			if m.State != cluster.IndexStateUnreported || m.Reason != cluster.IndexReasonOlderDeclaration || m.BuiltThrough != nil {
				t.Errorf("member on the older declaration: %+v", m)
			}
		case "new":
			if m.State != cluster.IndexStateBuilding || m.BuiltThrough == nil || *m.BuiltThrough != 9 || m.Error != "disk full" {
				t.Errorf("member on the rebuilt declaration: %+v", m)
			}
		}
	}
}

// TestIndexStateAfterRebuild: the namespace record's index_state judges
// readiness at the declaration's epoch, so members still reporting the
// replaced index (epoch 1, ready) do not make a rebuilt index (generation
// 1, epoch 2) read as ready.
func TestIndexStateAfterRebuild(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-agg"}`))
	scopes.scopes["ns-agg"] = map[string]any{}
	scopes.nodeOf["ns-agg"] = "g"
	scopes.indexes["ns-agg"] = []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user", Generation: 1}}
	instances.byGroup["g"] = []cluster.Instance{
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-agg", map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 99, Epoch: 1}}),
	}

	readState := func() (bool, int64) {
		var out struct {
			IndexState map[string]struct {
				Ready        bool  `json:"ready"`
				BuiltThrough int64 `json:"built_through"`
			} `json:"index_state"`
		}
		decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-agg", ""), &out)
		return out.IndexState["by_user"].Ready, out.IndexState["by_user"].BuiltThrough
	}

	if ready, built := readState(); ready || built != 0 {
		t.Fatalf("members on the replaced index: ready=%v built_through=%d, want false and 0", ready, built)
	}

	instances.byGroup["g"][0].Indexes["ns-agg"]["by_user"] = cluster.IndexState{State: "ready", BuiltThrough: 99, Epoch: 2}
	if ready, built := readState(); !ready || built != 99 {
		t.Fatalf("members on the rebuilt index: ready=%v built_through=%d, want true and 99", ready, built)
	}
}
