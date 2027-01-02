package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/buildinfo"
)

// newVersionHarness builds a directory server with the read gate ON (the
// case a naked client must still get past) so every version-route test
// below proves the route bypasses authorizeRead rather than merely
// happening to pass because no gate was ever configured.
func newVersionHarness(t *testing.T) *httptest.Server {
	t.Helper()

	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "register-token", discard())
	srv.Read = clustercredStatic("read-token")

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// TestVersionRoute_OpenExactShapeAndCaching proves the contract parley is
// built against: 200, the exact three-field JSON shape, the Cache-Control
// header, and — the point of the read gate being ON here — no
// Authorization header required even though CLUSTER_READ_TOKEN-equivalent
// reads are otherwise locked down.
func TestVersionRoute_OpenExactShapeAndCaching(t *testing.T) {
	old, oldStamp := buildinfo.Version, buildinfo.StatefsVersion
	buildinfo.Version = "v0.7.0"
	buildinfo.StatefsVersion = "v0.7.0"
	t.Cleanup(func() {
		buildinfo.Version = old
		buildinfo.StatefsVersion = oldStamp
	})

	ts := newVersionHarness(t)
	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type: %q, want application/json", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("Cache-Control: %q, want %q", cc, "public, max-age=300")
	}

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(body) != 3 {
		t.Fatalf("body has %d top-level fields, want exactly 3: %v", len(body), body)
	}
	if body["version"] != "v0.7.0" {
		t.Errorf("version: %v, want v0.7.0", body["version"])
	}
	if body["statefs"] != "v0.7.0" {
		t.Errorf("statefs: %v, want v0.7.0", body["statefs"])
	}
	minClients, ok := body["min_clients"].(map[string]any)
	if !ok {
		t.Fatalf("min_clients: %T, want an object", body["min_clients"])
	}
	if len(minClients) != 0 {
		t.Errorf("min_clients: %v, want empty (no MinClientVersions configured)", minClients)
	}
}

// TestVersionRoute_PostRefused proves the mux's own method enforcement
// answers 405 for a method this route never registered.
func TestVersionRoute_PostRefused(t *testing.T) {
	ts := newVersionHarness(t)
	resp, err := http.Post(ts.URL+"/api/v1/version", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status: %d, want 405", resp.StatusCode)
	}
}

// TestVersionRoute_MinClientsUnsetIsEmptyObject proves an unconfigured
// floor answers "min_clients": {} — never null, which a naive client's
// JSON decoder into map[string]string would otherwise choke on.
func TestVersionRoute_MinClientsUnsetIsEmptyObject(t *testing.T) {
	ts := newVersionHarness(t)
	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"min_clients":{}`)) {
		t.Fatalf("body: %s, want literal \"min_clients\":{}", raw)
	}
}

// TestVersionRoute_MinClientsConfigured proves a Server carrying a parsed
// MinClientVersions map serves it verbatim.
func TestVersionRoute_MinClientsConfigured(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "register-token", discard())
	srv.MinClientVersions = map[string]string{"parley": "0.3.17", "acme-app": "1.2.0"}

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		MinClients map[string]string `json:"min_clients"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	want := map[string]string{"parley": "0.3.17", "acme-app": "1.2.0"}
	if len(body.MinClients) != len(want) {
		t.Fatalf("min_clients: %v, want %v", body.MinClients, want)
	}
	for k, v := range want {
		if body.MinClients[k] != v {
			t.Errorf("min_clients[%q]: %q, want %q", k, body.MinClients[k], v)
		}
	}
}

// TestVersionRoute_ExactWireShape pins the response byte for byte, field
// ORDER included. Another team's client is already built
// against this document; a test on decoded fields alone would let a
// reordered or extra field through, and this route's whole job is to be
// the one thing a client can rely on before it trusts anything else.
func TestVersionRoute_ExactWireShape(t *testing.T) {
	old, oldStamp := buildinfo.Version, buildinfo.StatefsVersion
	buildinfo.Version = "v0.7.0"
	buildinfo.StatefsVersion = "v0.7.0"
	t.Cleanup(func() {
		buildinfo.Version = old
		buildinfo.StatefsVersion = oldStamp
	})

	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "register-token", discard())
	srv.MinClientVersions = map[string]string{"parley": "0.3.17"}

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	want := `{"version":"v0.7.0","statefs":"v0.7.0","min_clients":{"parley":"0.3.17"}}`
	if string(raw) != want {
		t.Fatalf("body:\n got %s\nwant %s", raw, want)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(want)) {
		t.Errorf("Content-Length: %q, want %d", cl, len(want))
	}
}

// TestVersionRoute_HeadAnswersHeadersWithNoBody proves HEAD works. Go's
// mux matches HEAD on a "GET" pattern, so a client (or a monitor) probing
// with HEAD must get the same status and headers — including the
// Content-Length the matching GET would carry — and no body.
func TestVersionRoute_HeadAnswersHeadersWithNoBody(t *testing.T) {
	ts := newVersionHarness(t)
	resp, err := http.Head(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("HEAD /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d, want 200", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("Cache-Control: %q, want %q", cc, "public, max-age=300")
	}
	if resp.ContentLength <= 0 {
		t.Errorf("Content-Length: %d, want the GET body's size", resp.ContentLength)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(raw) != 0 {
		t.Errorf("HEAD returned %d body bytes, want none: %s", len(raw), raw)
	}
}

// TestVersionRoute_BodyIsFrozenAtHandler proves the answer is marshalled
// ONCE at startup and served as bytes, which is what keeps this open
// route from allocating per request (security framework SC-34). The
// observable consequence — a write to MinClientVersions after Handler is
// not served — is the contract Server documents, so it is pinned here:
// if someone reverts to marshalling per request this test fails, and the
// field comment stops being true at the same moment.
func TestVersionRoute_BodyIsFrozenAtHandler(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "register-token", discard())
	srv.MinClientVersions = map[string]string{"parley": "0.3.17"}

	handler := srv.Handler()
	srv.MinClientVersions = map[string]string{"parley": "9.9.9"}

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/v1/version")
	if err != nil {
		t.Fatalf("GET /api/v1/version: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		MinClients map[string]string `json:"min_clients"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.MinClients["parley"] != "0.3.17" {
		t.Fatalf("min_clients[parley]: %q, want the value frozen at Handler time (0.3.17)", body.MinClients["parley"])
	}
}

// TestParseMinClientVersions_EmptyIsEmptyMap proves an unset/empty
// MIN_CLIENT_VERSIONS parses to an empty, non-nil map — the value the
// route must serve as {} rather than null.
func TestParseMinClientVersions_EmptyIsEmptyMap(t *testing.T) {
	got := api.ParseMinClientVersions("", discard())
	if got == nil {
		t.Fatal("got nil map, want empty non-nil map")
	}
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

// TestParseMinClientVersions_MultiEntryWithSpaces proves surrounding
// whitespace around a pair, its name, or its version is tolerated.
func TestParseMinClientVersions_MultiEntryWithSpaces(t *testing.T) {
	got := api.ParseMinClientVersions(" parley = 0.3.17 , acme-app=1.2.0 ", discard())
	want := map[string]string{"parley": "0.3.17", "acme-app": "1.2.0"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("got[%q]: %q, want %q", k, got[k], v)
		}
	}
}

// TestParseMinClientVersions_MalformedEntriesSkipped proves a malformed
// entry (no "=", empty name, empty version) is dropped while every other,
// well-formed entry in the same value still lands — and that each one is
// actually WARNED about rather than swallowed, since a silent drop is how
// an operator ends up believing a floor is live when it never parsed.
// Blank segments from stray commas are NOT warned about: there is no
// entry there to name.
func TestParseMinClientVersions_MalformedEntriesSkipped(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	raw := "parley=0.3.17,,noequals,=missingname,acme-app=,good=1.0.0,"
	got := api.ParseMinClientVersions(raw, log)
	assertFloors(t, got, map[string]string{"parley": "0.3.17", "good": "1.0.0"})

	warnings := strings.Count(logged.String(), "skipping malformed entry")
	if warnings != 3 {
		t.Errorf("malformed warnings: %d, want 3 (noequals, =missingname, acme-app=): %s", warnings, logged.String())
	}
}

// TestParseMinClientVersions_NilLoggerIsTolerated proves a nil logger is
// not a panic: the parser runs before the service has necessarily handed
// one over, and a malformed value must not take the process down.
func TestParseMinClientVersions_NilLoggerIsTolerated(t *testing.T) {
	got := api.ParseMinClientVersions("parley=0.3.17,broken", nil)
	assertFloors(t, got, map[string]string{"parley": "0.3.17"})
}

// TestParseMinClientVersions_DuplicateNameLastWins pins the documented
// rule for a repeated client name — last occurrence wins, like a repeated
// command-line flag. Without pinning it, the behaviour is an accident of
// map assignment that a later refactor could silently flip.
func TestParseMinClientVersions_DuplicateNameLastWins(t *testing.T) {
	got := api.ParseMinClientVersions("parley=0.3.17,parley=0.4.0", discard())
	assertFloors(t, got, map[string]string{"parley": "0.4.0"})
}

// TestParseMinClientVersions_NamesAreCaseSensitive pins that names pass
// through verbatim and are NOT folded: a client sends its own name, and
// only it knows the spelling it uses.
func TestParseMinClientVersions_NamesAreCaseSensitive(t *testing.T) {
	got := api.ParseMinClientVersions("Parley=1.0.0,parley=0.3.17", discard())
	assertFloors(t, got, map[string]string{"Parley": "1.0.0", "parley": "0.3.17"})
}

// TestParseMinClientVersions_VersionMayContainEquals pins that only the
// FIRST "=" splits a pair, so a pre-release version carrying "=" survives
// intact rather than being thrown away as malformed.
func TestParseMinClientVersions_VersionMayContainEquals(t *testing.T) {
	got := api.ParseMinClientVersions("parley=1.0=rc1", discard())
	assertFloors(t, got, map[string]string{"parley": "1.0=rc1"})
}

// TestParseMinClientVersions_EntryCapDropsTheRest proves the 64-name cap
// holds and warns once: this map becomes the body of an unauthenticated
// route, so its size must not be whatever an operator happened to paste.
func TestParseMinClientVersions_EntryCapDropsTheRest(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	pairs := make([]string, 0, 70)
	for i := range 70 {
		pairs = append(pairs, fmt.Sprintf("client%02d=1.0.%d", i, i))
	}
	got := api.ParseMinClientVersions(strings.Join(pairs, ","), log)

	if len(got) != 64 {
		t.Fatalf("got %d floors, want the 64-name cap", len(got))
	}
	if _, ok := got["client63"]; !ok {
		t.Error("client63 (the 64th name) should have been kept")
	}
	if _, ok := got["client64"]; ok {
		t.Error("client64 is past the cap and should have been dropped")
	}
	if n := strings.Count(logged.String(), "too many client names"); n != 1 {
		t.Errorf("cap warnings: %d, want exactly 1: %s", n, logged.String())
	}
}

// TestParseMinClientVersions_OverLongEntrySkipped proves one absurd entry
// is dropped without taking the well-formed entries beside it down, and
// that the Warn reports the LENGTH rather than echoing the value — a log
// line must not become the place the megabyte lands.
func TestParseMinClientVersions_OverLongEntrySkipped(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	huge := "bloat=" + strings.Repeat("9", 4096)
	got := api.ParseMinClientVersions("parley=0.3.17,"+huge, log)
	assertFloors(t, got, map[string]string{"parley": "0.3.17"})

	if !strings.Contains(logged.String(), "over-long entry") {
		t.Errorf("want an over-long warning, got: %s", logged.String())
	}
	if strings.Contains(logged.String(), strings.Repeat("9", 300)) {
		t.Error("the warning echoed the over-long value; it must log only the length")
	}
}

// assertFloors compares a parsed floor map against the expected one.
func assertFloors(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for name, version := range want {
		if got[name] != version {
			t.Errorf("got[%q]: %q, want %q", name, got[name], version)
		}
	}
}
