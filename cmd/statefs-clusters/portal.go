package main

import (
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed portal.html
var portalHTML []byte

// portal serves the cluster page and its two read-only JSON routes:
//
//	GET /api/clusters                 every cluster folder, and the kind clusters
//	GET /api/health?name=N[&kind=1]   a live check of one cluster's endpoints
//
// A health check probes only the links of a cluster it knows by name;
// no request names a URL to fetch.
type portal struct {
	a       *app
	kind    kindLister
	client  *http.Client
	timeout time.Duration
}

// kindLister lists local kind clusters; tests replace it.
type kindLister func(ctx context.Context) (names []string, err error)

func (a *app) cmdPortal(addr string) error {
	if err := loopbackOnly(addr); err != nil {
		return err
	}
	p := newPortal(a, listKind)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "portal: http://%s  (clusters in %s; Ctrl-C stops it)\n", ln.Addr(), a.dir)
	srv := &http.Server{Handler: p.handler(), ReadHeaderTimeout: 5 * time.Second}
	return srv.Serve(ln)
}

func newPortal(a *app, kind kindLister) *portal {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &portal{
		a:       a,
		kind:    kind,
		timeout: 4 * time.Second,
		client: &http.Client{
			Transport: tr,
			Timeout:   4 * time.Second,
			// A redirect is an answer: report it, do not follow it.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// loopbackOnly refuses a listen address that is not a loopback IP.
func loopbackOnly(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--addr %s: the portal listens on a loopback address only (127.0.0.1, ::1)", addr)
	}
	return nil
}

func (p *portal) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(portalHTML)
	})
	mux.HandleFunc("GET /api/clusters", p.clusters)
	mux.HandleFunc("GET /api/health", p.health)
	return guard(mux)
}

// guard answers only requests whose Host is a loopback name, so a web
// page elsewhere cannot reach the portal through DNS rebinding, and
// sets headers that keep the page out of frames and other origins.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "the portal answers on 127.0.0.1 or localhost only", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// clustersResponse is GET /api/clusters.
type clustersResponse struct {
	Dir      string         `json:"dir"`
	Repo     string         `json:"repo"`
	Now      time.Time      `json:"now"`
	Clusters []*clusterView `json:"clusters"`
	Kind     kindSection    `json:"kind"`
}

type kindSection struct {
	Installed bool          `json:"installed"`
	Error     string        `json:"error,omitempty"`
	Clusters  []kindCluster `json:"clusters"`
}

// kindCluster is one local kind cluster. Its links use the kind demo's
// host names (*.statefs.localhost) on the port kind maps to 127.0.0.1.
type kindCluster struct {
	Name     string    `json:"name"`
	Port     string    `json:"port,omitempty"`
	FromHere bool      `json:"from_here"`
	Links    []link    `json:"links"`
	Commands []command `json:"commands"`
}

func (p *portal) clusters(w http.ResponseWriter, r *http.Request) {
	resp, err := p.snapshot(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, resp)
}

func (p *portal) snapshot(ctx context.Context) (*clustersResponse, error) {
	folders, err := listFolders(p.a.dir)
	if err != nil {
		return nil, err
	}
	resp := &clustersResponse{Dir: p.a.dir, Repo: p.a.repo, Now: time.Now().UTC(), Clusters: []*clusterView{}}
	for _, f := range folders {
		resp.Clusters = append(resp.Clusters, view(f, p.a.self, p.a.repo))
	}
	resp.Kind = p.kindSection(ctx)
	return resp, nil
}

func (p *portal) kindSection(ctx context.Context) kindSection {
	ks := kindSection{Clusters: []kindCluster{}}
	if p.kind == nil {
		return ks
	}
	names, err := p.kind(ctx)
	if errors.Is(err, exec.ErrNotFound) {
		return ks
	}
	ks.Installed = true
	if err != nil {
		ks.Error = err.Error()
		return ks
	}
	for _, n := range names {
		ks.Clusters = append(ks.Clusters, p.kindCluster(ctx, n))
	}
	return ks
}

// kindDomain is the kind demo's domain (deploy/kind/up.sh).
const kindDomain = "statefs.localhost"

func (p *portal) kindCluster(ctx context.Context, name string) kindCluster {
	state := filepath.Join(p.a.repo, ".statefs", name)
	kc := kindCluster{Name: name, FromHere: fileExists(filepath.Join(state, "kind-config.yaml"))}
	kc.Port = kindPort(ctx, name, state)

	suffix := ""
	if kc.Port != "" && kc.Port != "80" {
		suffix = ":" + kc.Port
	}
	addr := "127.0.0.1:" + kc.Port
	mk := func(role, label, host, probe string) link {
		h := host + "." + kindDomain
		l := link{Role: role, Label: label, URL: "http://" + h + suffix, ProbePath: probe}
		if kc.Port != "" {
			l.ProbeAddr, l.ProbeHost = addr, h
		}
		return l
	}
	kc.Links = []link{
		mk("start", "start here", "start", "/"),
		mk("home", "home portal", "home", "/"),
		mk("console", "operator console", "console", "/"),
		mk("directory", "directory API", "directory", "/api/v1/version"),
	}

	kubeconfig := filepath.Join(state, "kubeconfig")
	env := ""
	if name != "statefs-demo" {
		env = "STATEFS_DEMO_NAME=" + name + " "
	}
	kc.Commands = []command{{"Show the demo (URLs, pods, where each password is)", env + "deploy/kind/show.sh"}}
	if kc.FromHere {
		kc.Commands = append(kc.Commands, command{"See the pods", fmt.Sprintf("kubectl --kubeconfig %s --context kind-%s get pods -A", shellQuote(kubeconfig), name)})
	}
	return kc
}

// kindPort is the host port kind maps to the ingress (container port
// 80): from docker, else from .statefs/<name>/port. It reads no
// kubeconfig.
func kindPort(ctx context.Context, name, state string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "port", name+"-control-plane", "80/tcp")
	cmd.Env = childEnv()
	out, err := cmd.Output()
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if _, port, err := net.SplitHostPort(strings.TrimSpace(line)); err == nil {
				return port
			}
		}
	}
	b, err := os.ReadFile(filepath.Join(state, "port"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// listKind runs `kind get clusters`. kind reads no kubeconfig for it.
func listKind(ctx context.Context) ([]string, error) {
	if _, err := exec.LookPath("kind"); err != nil {
		return nil, exec.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kind", "get", "clusters")
	cmd.Env = childEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kind get clusters: %v (is docker running?)", err)
	}
	var names []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			names = append(names, l)
		}
	}
	return names, nil
}

// probeResult is one endpoint's live answer.
type probeResult struct {
	Role   string `json:"role"`
	URL    string `json:"url"`
	State  string `json:"state"` // up | warn | down | skipped
	Code   int    `json:"code,omitempty"`
	Millis int64  `json:"ms,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func (p *portal) health(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	links, err := p.linksOf(r.Context(), name, r.URL.Query().Get("kind") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	results := make([]probeResult, len(links))
	var wg sync.WaitGroup
	for i, l := range links {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = p.probe(r.Context(), l)
		}()
	}
	wg.Wait()
	writeJSON(w, map[string]any{"name": name, "checked": time.Now().UTC(), "results": results})
}

// linksOf returns the links of the cluster called name: a cluster
// folder, or with isKind a kind cluster that `kind get clusters` lists.
func (p *portal) linksOf(ctx context.Context, name string, isKind bool) ([]link, error) {
	if !isKind {
		f, err := findFolder(p.a.dir, name)
		if err != nil {
			return nil, err
		}
		return view(f, p.a.self, p.a.repo).Links, nil
	}
	ks := p.kindSection(ctx)
	for _, kc := range ks.Clusters {
		if kc.Name == name {
			return kc.Links, nil
		}
	}
	return nil, fmt.Errorf("no kind cluster %q", name)
}

// probe asks one endpoint for its probe path. An HTTP answer below
// 500 means the endpoint is up (the operator console answers 401
// without its password), except 404: the host answers, but nothing
// serves the path (an ingress with no route for it, or a kind demo
// without the start page), which is "warn". A certificate error is
// "warn" too: the host answers, but a browser will not trust it (for
// example a Let's Encrypt staging certificate).
func (p *portal) probe(ctx context.Context, l link) probeResult {
	res := probeResult{Role: l.Role, URL: l.URL, State: "skipped"}
	if l.ProbePath == "" {
		return res
	}
	u, err := url.Parse(l.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		res.State, res.Detail = "down", "not an http(s) URL"
		return res
	}
	u.Path, u.RawQuery, u.Fragment, u.User = l.ProbePath, "", "", nil
	if l.ProbeAddr == "" && !underDomain(u.Hostname(), l.Domain) {
		res.Detail = "not checked: the host is not under the instance's domain"
		return res
	}

	client := p.client
	if l.ProbeAddr != "" {
		client = pinnedClient(p.client, l.ProbeAddr)
		u.Host = l.ProbeHost
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		res.State, res.Detail = "down", err.Error()
		return res
	}
	start := time.Now()
	resp, err := client.Do(req)
	res.Millis = time.Since(start).Milliseconds()
	if err != nil {
		res.State, res.Detail = classify(err)
		return res
	}
	resp.Body.Close()
	res.Code = resp.StatusCode
	switch {
	case resp.StatusCode >= 500:
		res.State = "down"
	case resp.StatusCode == http.StatusNotFound:
		res.State, res.Detail = "warn", "nothing serves this path"
	default:
		res.State = "up"
	}
	return res
}

// underDomain reports whether host is domain or a name under it. A
// state file can be a copy from anywhere, so the health check probes
// only the instance's own host names, never an address the state
// points it at (a loopback port, a metadata service).
func underDomain(host, domain string) bool {
	host, domain = strings.ToLower(host), strings.ToLower(domain)
	if domain == "" || net.ParseIP(host) != nil {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// pinnedClient is c dialing addr for every request: the kind demo's
// *.statefs.localhost names resolve in a browser, not always in Go.
func pinnedClient(c *http.Client, addr string) *http.Client {
	tr := c.Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	cc := *c
	cc.Transport = tr
	return &cc
}

func classify(err error) (state, detail string) {
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return "warn", "certificate not trusted: " + certErr.Err.Error()
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "down", "no DNS record"
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return "down", "timeout"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return "down", "connection refused"
	}
	return "down", err.Error()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}
