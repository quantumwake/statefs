package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/admit"
)

// newFloorDirectory is a directory with the read gate on and the floors
// given, as MIN_CLIENT_VERSIONS would set them.
func newFloorDirectory(t *testing.T, floors string) *httptest.Server {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "register-token", discard())
	srv.Read = clustercredStatic("read-token")
	srv.ChosenIDs = api.ChosenIDsAny
	srv.MinClientVersions = api.ParseMinClientVersions(floors, discard())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// send makes one request with the user agent given ("" sends none) and
// answers the status and the body.
func send(t *testing.T, ts *httptest.Server, method, path, ua string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", ua) // an empty value makes Go send no User-Agent
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read: %v", method, path, err)
	}
	return resp, body
}

// gated is a route that needs a credential: with none it answers 401, so a
// 426 there shows that the floor comes first.
const gated = "/api/v1/cluster/namespaces"

func TestAParleyBelowItsFloorGets426WithTheUpgradeCommands(t *testing.T) {
	ts := newFloorDirectory(t, "parley=0.10.0,statefs.ai=1.2.0")

	resp, body := send(t, ts, http.MethodGet, gated, "parley/0.9.3")
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status %d, want 426: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", cc)
	}

	var got struct {
		Error, Client, Version, Min, Message string
		Upgrade                              []string
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	_ = json.Unmarshal(body, &fields)
	if len(fields) != 6 {
		t.Errorf("body has %d fields, want 6: %s", len(fields), body)
	}
	if got.Error != "client_too_old" || got.Client != "parley" || got.Version != "0.9.3" || got.Min != "0.10.0" {
		t.Errorf("body %s", body)
	}
	want := []string{
		"parley upgrade",
		"curl -fsSL https://raw.githubusercontent.com/quantumwake/parley/main/install.sh | sh",
		"claude plugin update parley@parley",
	}
	if strings.Join(got.Upgrade, "\n") != strings.Join(want, "\n") {
		t.Errorf("upgrade %q, want %q", got.Upgrade, want)
	}
	// An older parley prints only the message: it must hold each command.
	for _, c := range want {
		if !strings.Contains(got.Message, c) {
			t.Errorf("the message does not name %q: %s", c, got.Message)
		}
	}
	if !strings.Contains(got.Message, "0.9.3") || !strings.Contains(got.Message, "0.10.0") {
		t.Errorf("the message does not name the two versions: %s", got.Message)
	}
}

func TestTheFloorComparesVersions(t *testing.T) {
	ts := newFloorDirectory(t, "parley=v0.10.0")
	cases := []struct {
		ua      string
		refused bool
	}{
		{"parley/0.9.3", true},
		{"parley/v0.9.3", true},
		{"parley/0.9.99", true},
		{"parley/0.3.17", true},
		{"parley/0.10.0-rc.1", true},
		{"parley/0.9.3 (darwin; arm64)", true},
		{"parley/0.9.3+build.5", true},
		{"parley/0.9.3+exp.sha.5114f85", true},
		{"parley/0.9.3-0", true},
		{"parley/0.10.0-rc.0", true},
		{"parley/0.10.0", false},
		{"parley/v0.10.0", false},
		{"parley/0.10.0+build.5", false},
		{"parley/0.10.1", false},
		{"parley/0.11.0-rc.1", false},
		{"parley/1.0.0", false},
	}
	for _, c := range cases {
		resp, body := send(t, ts, http.MethodGet, gated, c.ua)
		if refused := resp.StatusCode == http.StatusUpgradeRequired; refused != c.refused {
			t.Errorf("%q: status %d, refused %v, want %v: %s", c.ua, resp.StatusCode, refused, c.refused, body)
		}
	}
}

func TestTheProbesAreNeverRefused(t *testing.T) {
	ts := newFloorDirectory(t, "parley=0.10.0")
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/version"},
		{http.MethodHead, "/api/v1/version"},
		{http.MethodGet, "/health"},
		{http.MethodGet, "/readyz"},
		{http.MethodOptions, gated},
	} {
		resp, body := send(t, ts, r.method, r.path, "parley/0.1.0")
		if resp.StatusCode == http.StatusUpgradeRequired {
			t.Errorf("%s %s: 426, want the route's own answer: %s", r.method, r.path, body)
		}
	}
	// The version route still tells the old client its floor.
	resp, body := send(t, ts, http.MethodGet, "/api/v1/version", "parley/0.1.0")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"parley":"0.10.0"`) {
		t.Errorf("version route: %d %s", resp.StatusCode, body)
	}
}

func TestAClientThatIsNotAnOldParleyIsNotRefused(t *testing.T) {
	ts := newFloorDirectory(t, "parley=0.10.0")
	for _, ua := range []string{
		"",                                // no user agent
		"Go-http-client/1.1",              // another client
		"statefs/0.1.0",                   // another client with a version
		"curl/8.4.0 parley/0.1.0",         // parley is not the first product
		"Parley/0.1.0",                    // names are exact
		"xparley/0.1.0",                   // a longer name
		"parley",                          // no version
		"parley/",                         // an empty version
		"parley/dev",                      // a development build
		"parley/0.9",                      // not x.y.z
		"parley/0.9.3.1",                  // not x.y.z
		"parley/0.-1.0",                   // not a number
		"parley/0.9.3-",                   // an empty pre-release
		"parley/0.9.3-rc..1",              // an empty identifier
		"parley/0.9.3-rc_1",               // a character that is not allowed
		"parley/0.9.3+",                   // empty build metadata
		"parley/0.9.3+a..b",               // an empty identifier in build metadata
		"parley/0.9.3+a_b",                // a character that is not allowed in build metadata
		"parley/0.9.3+<script>",           // not build metadata
		"parley/00.9.3",                   // a leading zero
		"parley/0.09.3",                   // a leading zero
		"parley/0.9.03",                   // a leading zero
		"parley/0.9.3-rc.01",              // a leading zero in a numeric pre-release identifier
		"parley/99999999999999999999.0.0", // too large
		"parley/0.9.3-" + strings.Repeat("a", 70), // longer than a version may be: not read
	} {
		resp, body := send(t, ts, http.MethodGet, gated, ua)
		if resp.StatusCode == http.StatusUpgradeRequired {
			t.Errorf("%q: 426, want no change: %s", ua, body)
		}
	}
}

func TestNoFloorRefusesNothing(t *testing.T) {
	for _, floors := range []string{
		"",                 // not set (production today)
		"statefs.ai=1.2.0", // a floor for another client
		"parley=latest",    // a floor that is not a version
		"parley=0.10",      // a floor that is not x.y.z
		"parley=0.010.0",   // a floor with a leading zero
		"parley=0.10.0+",   // a floor with empty build metadata
	} {
		ts := newFloorDirectory(t, floors)
		resp, body := send(t, ts, http.MethodGet, gated, "parley/0.0.1")
		if resp.StatusCode == http.StatusUpgradeRequired {
			t.Errorf("floors %q: 426, want no change: %s", floors, body)
		}
	}
}

// TestTheProbesAreNeverMetered: the rate limiter skips the same requests as
// the floor. A CORS preflight is answered by the CORS layer before the
// floor, so this is the test of its exemption.
func TestTheProbesAreNeverMetered(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "", discard())
	srv.RateLimiter = admit.New(admit.Config{Rate: 0.001, Burst: 3})
	srv.TrustedProxies = mustDirProxies(t)
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	do := func(method, path string) int {
		req, _ := http.NewRequest(method, ts.URL+path, nil)
		req.Header.Set("X-Forwarded-For", "7.7.7.7")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, r := range []struct{ method, path string }{
		{http.MethodOptions, gated},
		{http.MethodGet, "/health"},
		{http.MethodGet, "/readyz"},
	} {
		for i := 0; i < 10; i++ {
			if got := do(r.method, r.path); got == http.StatusTooManyRequests {
				t.Fatalf("%s %s was metered: 429 at call %d", r.method, r.path, i+1)
			}
		}
	}
	// The same caller is metered on another route: the limiter is on.
	limited := false
	for i := 0; i < 6 && !limited; i++ {
		limited = do(http.MethodGet, gated) == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("the limiter refused nothing: the test does not test it")
	}
}
