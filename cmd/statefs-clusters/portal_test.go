package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testPortal(t *testing.T, dir string, kind kindLister) http.Handler {
	t.Helper()
	a, err := newApp("", dir, false, strings.NewReader(""), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return newPortal(a, kind).handler()
}

func get(t *testing.T, h http.Handler, host, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPortalClusters(t *testing.T) {
	h := testPortal(t, fixtureDir(t), func(context.Context) ([]string, error) { return nil, nil })
	rec := get(t, h, "127.0.0.1:8471", "/api/clusters")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, secretMarker) {
		t.Fatalf("the API returned a secret:\n%s", body)
	}
	var resp clustersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Clusters) != 3 || !resp.Kind.Installed {
		t.Errorf("clusters %d, kind %+v", len(resp.Clusters), resp.Kind)
	}
	// The probe internals stay on the server.
	if strings.Contains(body, "/api/v1/version") {
		t.Error("probe paths leaked into the API")
	}
}

func TestPortalPage(t *testing.T) {
	h := testPortal(t, fixtureDir(t), nil)
	rec := get(t, h, "localhost:8471", "/")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>statefs clusters</title>") {
		t.Fatalf("%d", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("headers = %v", rec.Header())
	}
	if get(t, h, "localhost:8471", "/other").Code != 404 {
		t.Error("/other is served")
	}
}

// A request whose Host is not a loopback name is refused, so a page on
// another site cannot read the portal through DNS rebinding.
func TestPortalRefusesForeignHost(t *testing.T) {
	h := testPortal(t, fixtureDir(t), nil)
	for _, host := range []string{"evil.example.com", "evil.example.com:8471", "10.0.0.5:8471", "0.0.0.0:8471"} {
		if rec := get(t, h, host, "/api/clusters"); rec.Code != http.StatusForbidden {
			t.Errorf("host %s: %d", host, rec.Code)
		}
	}
	for _, host := range []string{"127.0.0.1:8471", "localhost", "[::1]:8471"} {
		if rec := get(t, h, host, "/api/clusters"); rec.Code != 200 {
			t.Errorf("host %s: %d", host, rec.Code)
		}
	}
}

func TestLoopbackOnly(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8471", "[::1]:0", "localhost:9000", "127.0.0.2:1"} {
		if err := loopbackOnly(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{":8471", "0.0.0.0:8471", "192.168.1.2:80", "example.com:80", "nonsense"} {
		if err := loopbackOnly(bad); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

// The health check probes the cluster's own links: here a state whose
// urls point at local test servers.
func TestPortalHealth(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			fmt.Fprint(w, `{"version":"test"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized) // the operator console without its password
	}))
	defer up.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer broken.Close()
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0) // the expected bad-certificate handshake
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	// The state names hosts under its own domain, local.test; the test
	// client dials every such host on 127.0.0.1, keeping the port.
	port := func(u string) string { return u[strings.LastIndex(u, ":")+1:] }
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "local"), 0o700)
	state := fmt.Sprintf(`{"version":4,"outputs":{"domain":{"value":"local.test"},"urls":{"value":{
	  "directory":"http://directory.local.test:%s/?x=1","console":"http://user:pw@console.local.test:%s",
	  "query":"http://query.local.test:%s","home":"https://home.local.test:%s",
	  "first_member":"http://group-a-0.local.test:%s","home_signin":"http://home.local.test/signin/key"}}},"resources":[]}`,
		port(up.URL), port(up.URL), port(broken.URL), port(tlsSrv.URL), port(closedURL))
	os.WriteFile(filepath.Join(dir, "local", "terraform.tfstate"), []byte(state), 0o600)

	a, err := newApp("", dir, false, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	p := newPortal(a, nil)
	p.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, pt, _ := net.SplitHostPort(addr)
		var d net.Dialer
		return d.DialContext(ctx, network, "127.0.0.1:"+pt)
	}
	h := p.handler()
	rec := get(t, h, "127.0.0.1", "/api/health?name=local")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var body struct{ Results []probeResult }
	json.Unmarshal(rec.Body.Bytes(), &body)
	got := map[string]probeResult{}
	for _, r := range body.Results {
		got[r.Role] = r
	}
	check := func(role, state string, code int) {
		t.Helper()
		r := got[role]
		if r.State != state || r.Code != code {
			t.Errorf("%s = %+v, want %s %d", role, r, state, code)
		}
	}
	check("directory", "up", 200)
	check("console", "up", 401)
	check("query", "down", 502)
	check("home", "warn", 0) // self-signed: answers, not trusted
	check("first_member", "down", 0)
	check("home_signin", "skipped", 0)

	if rec := get(t, h, "127.0.0.1", "/api/health?name=nope"); rec.Code != 404 {
		t.Errorf("unknown cluster: %d", rec.Code)
	}
	if rec := get(t, h, "127.0.0.1", "/api/health?name=../local"); rec.Code != 404 {
		t.Errorf("path name: %d", rec.Code)
	}
}

func TestPortalKind(t *testing.T) {
	// A kind demo stand-in: answers for start.statefs.localhost on a
	// local port, which the probe dials directly.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Host, "start.statefs.localhost") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, "start here")
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]

	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, "deploy", "terraform", "digitalocean"), 0o700)
	os.WriteFile(filepath.Join(repo, "deploy", "terraform", "digitalocean", "main.tf"), nil, 0o600)
	state := filepath.Join(repo, ".statefs", "kind-test-nodocker")
	os.MkdirAll(state, 0o700)
	os.WriteFile(filepath.Join(state, "port"), []byte(port+"\n"), 0o600)
	os.WriteFile(filepath.Join(state, "kind-config.yaml"), nil, 0o600)

	a, err := newApp(repo, filepath.Join(repo, "statefs-clusters"), false, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	h := newPortal(a, func(context.Context) ([]string, error) { return []string{"kind-test-nodocker"}, nil }).handler()

	rec := get(t, h, "127.0.0.1", "/api/clusters")
	var resp clustersResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Kind.Clusters) != 1 {
		t.Fatalf("kind = %+v", resp.Kind)
	}
	kc := resp.Kind.Clusters[0]
	if kc.Port != port || !kc.FromHere || kc.Links[0].URL != "http://start.statefs.localhost:"+port {
		t.Errorf("kind cluster = %+v", kc)
	}
	if !strings.Contains(kc.Commands[0].Text, "STATEFS_DEMO_NAME=kind-test-nodocker deploy/kind/show.sh") {
		t.Errorf("commands = %+v", kc.Commands)
	}
	if !strings.Contains(kc.Commands[1].Text, "--context kind-kind-test-nodocker") {
		t.Errorf("kubectl command = %s", kc.Commands[1].Text)
	}

	rec = get(t, h, "127.0.0.1", "/api/health?name=kind-test-nodocker&kind=1")
	var body struct{ Results []probeResult }
	json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Results) == 0 || body.Results[0].Role != "start" || body.Results[0].State != "up" || body.Results[0].Code != 200 {
		t.Errorf("start page = %+v", body.Results)
	}
	if body.Results[1].Code != 404 || body.Results[1].State != "warn" {
		t.Errorf("home = %+v", body.Results[1])
	}
}

func TestPortalKindNotInstalledOrFailing(t *testing.T) {
	h := testPortal(t, fixtureDir(t), func(context.Context) ([]string, error) { return nil, exec.ErrNotFound })
	var resp clustersResponse
	json.Unmarshal(get(t, h, "127.0.0.1", "/api/clusters").Body.Bytes(), &resp)
	if resp.Kind.Installed {
		t.Error("kind shown as installed")
	}
	h = testPortal(t, fixtureDir(t), func(context.Context) ([]string, error) { return nil, errors.New("docker is down") })
	json.Unmarshal(get(t, h, "127.0.0.1", "/api/clusters").Body.Bytes(), &resp)
	if !resp.Kind.Installed || resp.Kind.Error != "docker is down" {
		t.Errorf("kind = %+v", resp.Kind)
	}
}

// A state can be a copy from anywhere: the health check refuses to
// probe a host outside the instance's domain, such as a loopback port
// or a cloud metadata address.
func TestPortalHealthOnlyUnderDomain(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "evil"), 0o700)
	state := fmt.Sprintf(`{"version":4,"outputs":{"domain":{"value":"evil.example.com"},"urls":{"value":{
	  "directory":%q,"console":"http://169.254.169.254","home":"http://evil.example.com.attacker.test"}}},"resources":[]}`, srv.URL)
	os.WriteFile(filepath.Join(dir, "evil", "terraform.tfstate"), []byte(state), 0o600)
	os.Mkdir(filepath.Join(dir, "nodomain"), 0o700)
	os.WriteFile(filepath.Join(dir, "nodomain", "terraform.tfstate"), []byte(fmt.Sprintf(`{"version":4,"outputs":{"urls":{"value":{"directory":%q}}},"resources":[]}`, srv.URL)), 0o600)

	h := testPortal(t, dir, nil)
	for _, name := range []string{"evil", "nodomain"} {
		var body struct{ Results []probeResult }
		json.Unmarshal(get(t, h, "127.0.0.1", "/api/health?name="+name).Body.Bytes(), &body)
		for _, r := range body.Results {
			if r.State != "skipped" {
				t.Errorf("%s: %s probed: %+v", name, r.Role, r)
			}
		}
	}
	if hit {
		t.Error("the portal reached a loopback address named by a state")
	}
}

func TestUnderDomain(t *testing.T) {
	for _, c := range []struct {
		host, domain string
		want         bool
	}{
		{"home.demo.inst.example.com", "demo.inst.example.com", true},
		{"demo.inst.example.com", "demo.inst.example.com", true},
		{"HOME.Demo.inst.example.com", "demo.inst.example.com", true},
		{"xdemo.inst.example.com", "demo.inst.example.com", false},
		{"demo.inst.example.com.evil.test", "demo.inst.example.com", false},
		{"127.0.0.1", "127.0.0.1", false},
		{"home.demo.test", "", false},
	} {
		if got := underDomain(c.host, c.domain); got != c.want {
			t.Errorf("underDomain(%q, %q) = %v", c.host, c.domain, got)
		}
	}
}
