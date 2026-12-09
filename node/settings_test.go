package node

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
)

// clusterRequest issues one request straight against the rig's directory
// HTTP API — the namespace routes a member's directory.Client does not
// expose (creation, cordon, index declaration) — and decodes a JSON
// object response.
func clusterRequest(t *testing.T, method, url string, body any) map[string]any {
	t.Helper()

	var payload []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, url, err)
		}

		payload = encoded
	}

	request, err := http.NewRequest(method, url, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}

	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}

	defer response.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(response.Body).Decode(&out); err != nil {
		t.Fatalf("decode %s %s: %v", method, url, err)
	}

	return out
}

// TestSettingsPullConvergesWithoutFanout is S1/S2/S6/S7 together: every
// member advertises an unreachable control URL, so the directory's push
// fanouts (birth indexes, cordon, a later PATCH) all fail — yet a member
// started before the declaration, and one started AFTER it, both end up
// holding it, purely from the settings pull (RFC-0018 §10).
func TestSettingsPullConvergesWithoutFanout(t *testing.T) {
	r := newRig(t)
	namespace := "settings-converge-" + time.Now().Format("150405.000000")

	a := r.member("a", withUnreachableBaseURL)
	r.pinNamespace(namespace) // placement must land on THIS rig's group, not a stranger's

	created := clusterRequest(t, http.MethodPost, r.dirURL+"/api/v1/cluster/namespaces", map[string]any{
		"namespace": namespace,
		"indexes":   []map[string]any{{"name": "by_user", "type": "hash", "column": "user"}},
	})
	if converged, _ := created["index_converged"].(bool); converged {
		t.Fatal("index_converged = true with an unreachable member — the birth fanout should have failed")
	}

	cordonResponse := clusterRequest(t, http.MethodPost, r.dirURL+"/api/v1/cluster/namespaces/"+namespace+"/cordon", nil)
	assertFanoutDidNotConverge(t, cordonResponse)

	oneHash := []index.Definition{{Name: "by_user", Type: "hash", Column: "user"}}
	await(t, "a holds the birth declaration via the pull", 5*time.Second, func() bool {
		definitions, err := a.eng.IndexDefinitions(namespace)
		return err == nil && reflect.DeepEqual(definitions, oneHash)
	})
	await(t, "a is cordoned via the pull", 5*time.Second, func() bool { return a.Cordoned(namespace) })

	// The pull applies each namespace first and records the version
	// after the whole batch (settings.go applySettings), so a member can
	// be cordoned a moment before its SettingsVersion moves. Wait for it.
	await(t, "a records the settings version of the cordon", 5*time.Second, func() bool {
		return a.Status().SettingsVersion > 0
	})
	versionAfterCordon := a.Status().SettingsVersion

	b := r.member("b", withUnreachableBaseURL) // joins AFTER the declaration and the cordon

	await(t, "b holds the birth declaration via the pull", 5*time.Second, func() bool {
		definitions, err := b.eng.IndexDefinitions(namespace)
		return err == nil && reflect.DeepEqual(definitions, oneHash)
	})
	await(t, "b is cordoned via the pull", 5*time.Second, func() bool { return b.Cordoned(namespace) })

	twoIndexes := []index.Definition{
		{Name: "by_user", Type: "hash", Column: "user"},
		{Name: "by_seq", Type: "btree", Column: "seq"},
	}
	patched := clusterRequest(t, http.MethodPatch, r.dirURL+"/api/v1/cluster/namespaces/"+namespace+"/indexes", map[string]any{
		"indexes": []map[string]any{
			{"name": "by_user", "type": "hash", "column": "user"},
			{"name": "by_seq", "type": "btree", "column": "seq"},
		},
	})
	if converged, _ := patched["converged"].(bool); converged {
		t.Fatal("indexes PATCH converged = true with an unreachable member — the fanout should have failed")
	}

	clusterRequest(t, http.MethodPost, r.dirURL+"/api/v1/cluster/namespaces/"+namespace+"/uncordon", nil)

	for _, member := range []*Node{a, b} {
		member := member
		await(t, "converges to the changed declaration and uncordon", 5*time.Second, func() bool {
			definitions, err := member.eng.IndexDefinitions(namespace)
			return err == nil && reflect.DeepEqual(definitions, twoIndexes) && !member.Cordoned(namespace)
		})
	}

	if versionAfterCordon <= 0 {
		t.Fatalf("SettingsVersion did not move past the initial cordon: %d", versionAfterCordon)
	}

	await(t, "a and b converge on the same applied settings version", 5*time.Second, func() bool {
		aVersion, bVersion := a.Status().SettingsVersion, b.Status().SettingsVersion
		return aVersion == bVersion && aVersion > versionAfterCordon
	})
}

// assertFanoutDidNotConverge checks a cordon (or durability) fanout
// response's `members` map: with every member unreachable, it must hold
// no "ok" outcome.
func assertFanoutDidNotConverge(t *testing.T, response map[string]any) {
	t.Helper()

	memberOutcomes, _ := response["members"].(map[string]any)
	if len(memberOutcomes) == 0 {
		t.Fatal("fanout reported no member outcomes — expected at least one (unreachable) member")
	}

	for memberID, outcome := range memberOutcomes {
		if outcome == "ok" {
			t.Fatalf("fanout reported ok for %s despite an unreachable member", memberID)
		}
	}
}

// TestHeartbeatAckMismatchKicksPull is S2: a member's applied version is
// forced stale (as if a pull had already run against an earlier group
// state); a namespace is then cordoned through the directory, and the
// member converges — which can only be the NEXT heartbeat ack's version
// mismatch kicking settingsLoop, since register()'s own kick already
// fired and settled before the mismatch was manufactured.
func TestHeartbeatAckMismatchKicksPull(t *testing.T) {
	r := newRig(t)
	namespace := "settings-ack-mismatch-" + time.Now().Format("150405.000000")

	a := r.member("a", withUnreachableBaseURL)
	r.pinNamespace(namespace) // placement must land on THIS rig's group, not a stranger's

	await(t, "a's registration pull settles", 5*time.Second, func() bool {
		return a.Status().SettingsVersion == 0
	})

	clusterRequest(t, http.MethodPost, r.dirURL+"/api/v1/cluster/namespaces", map[string]any{"namespace": namespace})

	a.settingsApplied.Store(0) // matches the pre-cordon version — the mismatch below is the cordon's bump, not this line

	clusterRequest(t, http.MethodPost, r.dirURL+"/api/v1/cluster/namespaces/"+namespace+"/cordon", nil)

	await(t, "a converges via the heartbeat ack mismatch", 5*time.Second, func() bool { return a.Cordoned(namespace) })
}

// newSettingsTestNode builds a bare Node over a fresh temp engine, aimed
// at directoryURL — no Postgres, no Start — for tests that exercise the
// pull and its apply path directly.
func newSettingsTestNode(t *testing.T, directoryURL string) *Node {
	t.Helper()

	tempDir := t.TempDir()
	engineConfig := engine.DefaultConfig()
	engineConfig.LocalPath = filepath.Join(tempDir, "blocks")
	engineConfig.ManifestPath = filepath.Join(tempDir, "statefs.db")
	engineConfig.WALEnabled = true

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(engineConfig, quiet)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}

	t.Cleanup(func() { _ = eng.Close() })

	member, err := New(Config{
		GroupID: "group", InstanceID: "instance", BaseURL: "http://127.0.0.1:1",
		Engine: eng, Directory: directory.New(directoryURL, "", nil),
		Logger: quiet,
	})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	return member
}

// TestApplySettingsIsIdempotent is I-5: applying the same GroupSettings
// twice leaves cordon, floor, and the index declaration exactly as they
// were; a changed declaration replaces it; a nil and an empty declaration
// both answer "declares nothing".
func TestApplySettingsIsIdempotent(t *testing.T) {
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	ctx := context.Background()
	namespace := "idempotent"

	settingsWith := func(indexes []cluster.IndexDefinition) cluster.GroupSettings {
		return cluster.GroupSettings{
			SettingsVersion: 1,
			Namespaces: []cluster.NamespaceSettings{{
				Namespace: namespace, Cordoned: true, Durability: "sync", Indexes: indexes,
			}},
		}
	}

	assertApplied := func(want []index.Definition) {
		t.Helper()

		if !member.Cordoned(namespace) {
			t.Fatal("expected cordoned")
		}

		if !member.SyncFloor(namespace) {
			t.Fatal("expected sync floor")
		}

		definitions, err := member.eng.IndexDefinitions(namespace)
		if err != nil {
			t.Fatalf("index definitions: %v", err)
		}

		if !reflect.DeepEqual(definitions, want) {
			t.Fatalf("index definitions = %+v, want %+v", definitions, want)
		}
	}

	oneHash := cluster.IndexDefinition{Name: "by_user", Type: "hash", Column: "user"}
	settings := settingsWith([]cluster.IndexDefinition{oneHash})

	if refused := member.applySettings(ctx, settings); refused != 0 {
		t.Fatalf("refused = %d, want 0", refused)
	}

	assertApplied([]index.Definition{{Name: "by_user", Type: "hash", Column: "user"}})

	// Applying the SAME settings again (I-5): must stay a no-op.
	if refused := member.applySettings(ctx, settings); refused != 0 {
		t.Fatalf("refused = %d, want 0", refused)
	}

	assertApplied([]index.Definition{{Name: "by_user", Type: "hash", Column: "user"}})

	changed := settingsWith([]cluster.IndexDefinition{
		oneHash,
		{Name: "by_seq", Type: "btree", Column: "seq"},
	})
	member.applySettings(ctx, changed)
	assertApplied([]index.Definition{
		{Name: "by_user", Type: "hash", Column: "user"},
		{Name: "by_seq", Type: "btree", Column: "seq"},
	})

	member.applySettings(ctx, settingsWith(nil))
	if definitions, err := member.eng.IndexDefinitions(namespace); err != nil || definitions != nil {
		t.Fatalf("index definitions after a nil declaration = %+v (%v), want nil", definitions, err)
	}

	// Re-declare, then drop to an EMPTY (not nil) declaration: both mean
	// "declares nothing" and must answer the same.
	member.applySettings(ctx, changed)
	member.applySettings(ctx, settingsWith([]cluster.IndexDefinition{}))
	if definitions, err := member.eng.IndexDefinitions(namespace); err != nil || definitions != nil {
		t.Fatalf("index definitions after an empty declaration = %+v (%v), want nil", definitions, err)
	}
}

// settingsStub serves GET /api/v1/cluster/groups/{id}/settings with one
// canned answer and counts the calls, so the pull's OUTCOME handling can
// be exercised with no Postgres and no real directory. It answers the
// settings route only; anything else is a 404, which is what an older
// directory answers for the whole route (S8).
func settingsStub(t *testing.T, status int, body cluster.GroupSettings) (baseURL string, calls *atomic.Int64) {
	t.Helper()

	calls = &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(body)
			return
		}

		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))

	t.Cleanup(server.Close)
	return server.URL, calls
}

// TestPullSettingsRecordsTheVersionDespiteARefusedNamespace is S4: a
// namespace whose declaration the engine refuses is logged and counted,
// the pass still applies every OTHER namespace, and the pulled version is
// still recorded as applied — so the refusal is not retried on the next
// ack, only on the next settings change.
func TestPullSettingsRecordsTheVersionDespiteARefusedNamespace(t *testing.T) {
	refused := cluster.NamespaceSettings{
		Namespace: "refused-namespace", Durability: "async",
		Indexes: []cluster.IndexDefinition{{Name: "by_user", Type: "no-such-type", Column: "user"}},
	}
	accepted := cluster.NamespaceSettings{
		Namespace: "accepted-namespace", Cordoned: true, Durability: "sync",
		Indexes: []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user"}},
	}

	// The refused namespace comes FIRST: the pass must carry on past it.
	baseURL, calls := settingsStub(t, http.StatusOK, cluster.GroupSettings{
		NodeID: "group", SettingsVersion: 7,
		Namespaces: []cluster.NamespaceSettings{refused, accepted},
	})

	member := newSettingsTestNode(t, baseURL)
	if err := member.pullSettings(context.Background()); err != nil {
		t.Fatalf("pullSettings: %v", err)
	}

	if calls.Load() != 1 {
		t.Fatalf("settings route called %d time(s), want 1", calls.Load())
	}

	if applied := member.settingsApplied.Load(); applied != 7 {
		t.Fatalf("settingsApplied = %d, want 7 (S4: a refusal still records the version)", applied)
	}

	report := member.settingsStatus()
	if report.Version != 7 || report.Namespaces != 2 || report.Refused != 1 {
		t.Fatalf("report = %+v, want version 7, 2 namespaces, 1 refused", report)
	}

	if !member.Cordoned("accepted-namespace") || !member.SyncFloor("accepted-namespace") {
		t.Fatal("the namespace AFTER the refused one was not applied — the pass aborted")
	}

	definitions, err := member.eng.IndexDefinitions("accepted-namespace")
	if err != nil || !reflect.DeepEqual(definitions, []index.Definition{{Name: "by_user", Type: "hash", Column: "user"}}) {
		t.Fatalf("accepted declaration = %+v (%v)", definitions, err)
	}

	if definitions, err := member.eng.IndexDefinitions("refused-namespace"); err != nil || definitions != nil {
		t.Fatalf("refused namespace declared %+v (%v), want nothing", definitions, err)
	}
}

// TestMemberCORSOriginsComeFromTheSettingsPull is RFC-0019 §15.11's named
// oracle for D-A9: a pull carrying cors_origins changes what CORSOrigins
// answers within one apply, and a later pull whose field is empty clears
// it back out — applySettings is CORSOrigins' one writer, exactly as it
// is for cordon and durability, so there is nothing else to converge.
func TestMemberCORSOriginsComeFromTheSettingsPull(t *testing.T) {
	baseURL, _ := settingsStub(t, http.StatusOK, cluster.GroupSettings{
		NodeID: "group", SettingsVersion: 3,
		CORSOrigins: []string{"https://app.example.com"},
	})

	member := newSettingsTestNode(t, baseURL)
	if got := member.CORSOrigins(); len(got) != 0 {
		t.Fatalf("CORSOrigins before any pull = %v, want empty", got)
	}

	if err := member.pullSettings(context.Background()); err != nil {
		t.Fatalf("pullSettings: %v", err)
	}

	if got := member.CORSOrigins(); len(got) != 1 || got[0] != "https://app.example.com" {
		t.Fatalf("CORSOrigins after pull = %v, want [https://app.example.com]", got)
	}

	// A pull without the field (the zero value: no origins) clears it —
	// the directory answering "nothing configured" must win, not be
	// mistaken for "the field was not sent".
	member.applySettings(context.Background(), cluster.GroupSettings{SettingsVersion: 4})
	if got := member.CORSOrigins(); len(got) != 0 {
		t.Fatalf("CORSOrigins after a pull with none = %v, want empty", got)
	}
}

// TestPullSettingsAgainstADirectoryWithoutTheRouteStopsRePulling is S8: a
// 404 makes the member claim the version its last ack carried, so the
// heartbeat loop's mismatch test stops firing, and it arms the log-once
// flag that register() clears for the next registration.
func TestPullSettingsAgainstADirectoryWithoutTheRouteStopsRePulling(t *testing.T) {
	baseURL, calls := settingsStub(t, http.StatusNotFound, cluster.GroupSettings{})
	member := newSettingsTestNode(t, baseURL)
	member.settingsSeen.Store(4) // the version the last heartbeat ack carried

	member.runSettingsPull(context.Background())

	if calls.Load() != 1 {
		t.Fatalf("settings route called %d time(s), want 1", calls.Load())
	}

	if applied := member.settingsApplied.Load(); applied != member.settingsSeen.Load() {
		t.Fatalf("settingsApplied = %d, want %d — the ack mismatch would keep re-kicking",
			applied, member.settingsSeen.Load())
	}

	if !member.settingsNotFoundLogged.Load() {
		t.Fatal("the once-per-registration log flag was not armed")
	}

	if report := member.settingsStatus(); report.Error == "" {
		t.Fatal("a refused route left no error on the status report")
	}
}

// TestSameIndexDefinitions is a table test over sameIndexDefinitions:
// nil and empty compare equal, order matters, and every field is
// compared.
func TestSameIndexDefinitions(t *testing.T) {
	byUser := index.Definition{Name: "by_user", Type: "hash", Column: "user"}
	bySeq := index.Definition{Name: "by_seq", Type: "btree", Column: "seq"}
	byUserBTree := index.Definition{Name: "by_user", Type: "btree", Column: "user"}

	tests := []struct {
		name string
		a, b []index.Definition
		want bool
	}{
		{"both nil", nil, nil, true},
		{"nil and empty", nil, []index.Definition{}, true},
		{"both empty", []index.Definition{}, []index.Definition{}, true},
		{"equal single", []index.Definition{byUser}, []index.Definition{byUser}, true},
		{"equal multiple", []index.Definition{byUser, bySeq}, []index.Definition{byUser, bySeq}, true},
		{"different order", []index.Definition{byUser, bySeq}, []index.Definition{bySeq, byUser}, false},
		{"different length", []index.Definition{byUser}, nil, false},
		{"different field", []index.Definition{byUser}, []index.Definition{byUserBTree}, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sameIndexDefinitions(test.a, test.b); got != test.want {
				t.Fatalf("sameIndexDefinitions(%+v, %+v) = %v, want %v", test.a, test.b, got, test.want)
			}
		})
	}
}
