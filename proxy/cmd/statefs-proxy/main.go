// statefs-proxy is RFC-0027's stream proxy: one live tail per namespace
// from a member, fanned out to every viewer watching it, behind the same
// route and the same ticket check a member has.
//
// It holds no credential of its own. Every upstream request is signed with
// the ticket of a viewer it has just verified (pkg/upstream, pkg/member),
// and it resolves a namespace through the directory with that same ticket.
// It fetches the ticket verify key as a member does and refuses to start
// without one: there is no open mode (§6.3.1 condition 3).
//
// Knobs (all PROXY_*, mirroring MEMBER_EVENTS_*):
//
//	PROXY_LISTEN                          address (default :8090)
//	PROXY_DIRECTORY_URL                   the directory (required)
//	PROXY_REPLICA                         this replica's name in X-Statefs-Via (default the hostname)
//	PROXY_UPSTREAM_MAX                    distinct upstreams; 0 = off: the route is not served (default 0)
//	PROXY_DOWNSTREAM_MAX                  viewer connections; 0 = the route is not served (default 0)
//	PROXY_DOWNSTREAM_MAX_PER_NAMESPACE    (default 32)
//	PROXY_DOWNSTREAM_MAX_PER_IDENTITY     (default 64; 0 = no bound)
//	PROXY_EVENTS_WRITE_TIMEOUT / HEARTBEAT / MAX_LIFE / SNDBUF
//	PROXY_WINDOW / PROXY_VIEWER_BUFFER / PROXY_ROTATION
//	PROXY_IN_CLUSTER=1                    dial members by their in-cluster URL
//	PROXY_RATE_PER_IP                     the admission gate in front of the ticket check, requests/s per
//	                                      forwarded client IP (0 = off); PROXY_TRUSTED_PROXIES the CIDRs
//	                                      whose X-Forwarded-For is believed
//	PROXY_CORS_ORIGINS                    exact browser origins allowed with a ticket of ANY tenant, comma-separated;
//	                                      "" = none; "*" is dropped
//	PROXY_CORS_ORIGINS_BY_TENANT          origins allowed with a ticket of one tenant only:
//	                                      "tenant=origin|origin;tenant=origin" (both empty = no CORS headers)
//	PROXY_ROUTE_CACHE_MAX                 namespaces whose member is remembered (default 4096)
//	PROXY_UPSTREAM_HEADER_TIMEOUT         how long a member may take to answer a status line (default 30s)
//	PROXY_SHUTDOWN_GRACE                  on SIGTERM, how long open streams may take to end after
//	                                      their closing `expired` (default 10s; 0 = the default); the exit is 0
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/proxy/pkg/listener"
	"github.com/quantumwake/statefs/proxy/pkg/member"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// ErrNoVerifyKey: the directory advertises no ticket key. A member runs
// open then; the proxy does not start.
var ErrNoVerifyKey = errors.New("statefs-proxy: the directory advertises no ticket key; the proxy has no open mode")

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, logger)
	stop()
	if err != nil {
		logger.Error("statefs-proxy exited", "error", err)
		os.Exit(1)
	}
}

// config is everything the binary reads from its environment.
type config struct {
	directory      string
	replica        string
	listen         string
	inCluster      bool
	routeCacheMax  int
	headerTimeout  time.Duration // PROXY_UPSTREAM_HEADER_TIMEOUT
	shutdownGrace  time.Duration // PROXY_SHUTDOWN_GRACE
	ratePerIP      float64
	trustedProxies []string
	upstream       upstream.Config
	listener       listener.Config
}

// defaultShutdownGrace is how long a SIGTERM waits for the streams to
// drain before it closes what is left. It is under Kubernetes' own 30 s.
const defaultShutdownGrace = 10 * time.Second

// loadConfig reads the PROXY_* environment. A missing directory or a CORS
// policy that cannot be read is an error: the proxy does not start on a
// guess. Any other malformed number keeps its default, with a warning.
func loadConfig(logger *slog.Logger) (config, error) {
	directory := strings.TrimRight(os.Getenv("PROXY_DIRECTORY_URL"), "/")
	if directory == "" {
		return config{}, errors.New("PROXY_DIRECTORY_URL is required")
	}
	origins, err := listener.ParseOrigins(os.Getenv("PROXY_CORS_ORIGINS"), os.Getenv("PROXY_CORS_ORIGINS_BY_TENANT"))
	if err != nil {
		return config{}, err
	}
	if origins.Shared() > 1 {
		logger.Warn("PROXY_CORS_ORIGINS lists more than one origin, and each may present a ticket of ANY tenant; list an application's origins under its tenant in PROXY_CORS_ORIGINS_BY_TENANT", "shared_origins", origins.Shared())
	}
	cfg := config{
		directory:      directory,
		replica:        os.Getenv("PROXY_REPLICA"),
		listen:         os.Getenv("PROXY_LISTEN"),
		inCluster:      os.Getenv("PROXY_IN_CLUSTER") == "1",
		routeCacheMax:  envInt(logger, "PROXY_ROUTE_CACHE_MAX", defaultRouteCacheMax),
		headerTimeout:  envDuration(logger, "PROXY_UPSTREAM_HEADER_TIMEOUT", member.DefaultHeaderTimeout),
		shutdownGrace:  envDuration(logger, "PROXY_SHUTDOWN_GRACE", defaultShutdownGrace),
		ratePerIP:      envFloat(logger, "PROXY_RATE_PER_IP", 0),
		trustedProxies: splitComma(os.Getenv("PROXY_TRUSTED_PROXIES")),
		upstream: upstream.Config{
			MaxUpstreams: envInt(logger, "PROXY_UPSTREAM_MAX", 0),
			Window:       envInt(logger, "PROXY_WINDOW", 0),
			ViewerBuffer: envInt(logger, "PROXY_VIEWER_BUFFER", 0),
			Rotation:     envDuration(logger, "PROXY_ROTATION", 0),
		},
		listener: listener.Config{
			MaxDownstream:   envInt(logger, "PROXY_DOWNSTREAM_MAX", 0),
			MaxPerNamespace: envInt(logger, "PROXY_DOWNSTREAM_MAX_PER_NAMESPACE", 0),
			MaxPerIdentity:  envInt(logger, "PROXY_DOWNSTREAM_MAX_PER_IDENTITY", listener.DefaultMaxPerIdentity),
			WriteTimeout:    envDuration(logger, "PROXY_EVENTS_WRITE_TIMEOUT", 0),
			Heartbeat:       envDuration(logger, "PROXY_EVENTS_HEARTBEAT", 0),
			MaxLife:         envDuration(logger, "PROXY_EVENTS_MAX_LIFE", 0),
			SendBuffer:      envInt(logger, "PROXY_EVENTS_SNDBUF", 0),
			Origins:         origins,
		},
	}
	if cfg.replica == "" {
		cfg.replica, _ = os.Hostname()
	}
	if cfg.listen == "" {
		cfg.listen = ":8090"
	}
	// A grace of 0 would close every stream before its `expired` frame is
	// written; 0 means the default, as for the other knobs.
	if cfg.shutdownGrace <= 0 {
		cfg.shutdownGrace = defaultShutdownGrace
	}
	return cfg, nil
}

// run reads the environment, fetches the verify key, listens, and serves
// until ctx ends (SIGTERM or an interrupt in main).
func run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := loadConfig(logger)
	if err != nil {
		return err
	}
	verifier, err := fetchVerifier(ctx, cfg.directory, logger)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	return serve(ctx, logger, cfg, verifier, ln)
}

// serve wires the proxy over ln and serves until ctx ends. Then it stops
// accepting, sends every open stream `expired` (listener.Handler.Drain),
// and waits up to cfg.shutdownGrace for the streams to end. A stream that
// is still open after the grace is a viewer that stopped reading; its
// connection is closed, and the exit is still clean: every viewer was
// told to reconnect, and none loses a row.
func serve(ctx context.Context, logger *slog.Logger, cfg config, verifier *ticket.Verifier, ln net.Listener) error {
	src := &member.Source{Replica: cfg.replica, HeaderTimeout: cfg.headerTimeout}
	mgr := upstream.New(cfg.upstream, src)
	res := &resolver{directory: cfg.directory, replica: cfg.replica, inCluster: cfg.inCluster,
		max: cfg.routeCacheMax, routes: map[string]string{}, until: map[string]time.Time{}}
	h, err := listener.New(cfg.listener, verifier, mgr, res)
	if err != nil {
		ln.Close()
		return err
	}

	gate, gerr := listener.NewAdmission(cfg.ratePerIP, cfg.trustedProxies)
	if gerr != nil {
		logger.Warn("some PROXY_TRUSTED_PROXIES were unparseable and skipped", "error", gerr)
	}
	if cfg.ratePerIP == 0 {
		// The member's own default is off too; the chart is where it is
		// turned on (a security review asked for this). Said out loud at startup so
		// a replica running without the gate is never a surprise.
		logger.Warn("PROXY_RATE_PER_IP is 0: the admission gate in front of the ticket check is OFF; anyone can make this replica verify signatures at line rate")
	}
	cors := cfg.listener.Origins.Allowlist()

	mux := http.NewServeMux()
	served := h.Register(mux)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		st := h.Stats()
		writeJSON(w, map[string]any{
			"replica": cfg.replica, "route_served": served,
			"upstream_streams_open": mgr.Open(), "upstream_reconnects_total": mgr.Reopened(), "upstream_subjects": mgr.Subjects(),
			"downstream_streams_open": st.Open, "downstream_refused_total": st.RefusedTotal, "admission_refused_total": gate.Refused(),
			"downstream_refused_ticket": st.RefusedTicket, "downstream_refused_origin": st.RefusedOrigin, "downstream_refused_cap": st.RefusedCap, "downstream_refused_position": st.RefusedPosition, "downstream_refused_upstream": st.RefusedUpstream,
			"downstream_slow_closes_total": st.SlowTotal, "downstream_deadline_closes_total": st.DeadlineTotal, "downstream_gap_closes_total": st.GapTotal, "downstream_expired_total": st.ExpiredTotal,
			"downstream_drained_total": st.DrainedTotal,
		})
	})

	srv := &http.Server{
		Handler:           gate.Wrap(listener.CORS(cors, mux)), // the gate first, then CORS, then the route
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ConnContext:       listener.TailConnContext, // a stream bounds its own socket send buffer
	}
	srv.RegisterOnShutdown(h.Drain) // Shutdown does not cancel a stream's context; Drain ends each one
	logger.Info("statefs-proxy listening", "addr", ln.Addr().String(), "replica", cfg.replica, "route_served", served,
		"upstream_max", cfg.upstream.MaxUpstreams, "downstream_max", cfg.listener.MaxDownstream,
		"rate_per_ip", cfg.ratePerIP, "cors_origins", len(cors), "route_cache_max", res.max)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownGrace)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Warn("some streams did not end within the shutdown grace; closing them", "grace", cfg.shutdownGrace)
		_ = srv.Close()
		err = nil
	}
	logger.Info("statefs-proxy stopped", "drained", h.Stats().DrainedTotal)
	return err
}

// fetchVerifier asks the directory for the ticket verify key exactly as a
// member does — and, unlike a member, treats a 404 as fatal: the proxy
// never runs open. Transient errors retry, then fail startup.
func fetchVerifier(ctx context.Context, directoryURL string, logger *slog.Logger) (*ticket.Verifier, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, directoryURL+"/auth/ticket/pubkey", nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, ErrNoVerifyKey
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("directory answered HTTP %d", resp.StatusCode)
			continue
		}
		var out struct {
			PublicKey string `json:"public_key"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			lastErr = err
			continue
		}
		pub, err := base64.StdEncoding.DecodeString(out.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("directory advertised a malformed ticket key")
		}
		logger.Info("ticket verify key fetched from the directory")
		return ticket.NewVerifier(ed25519.PublicKey(pub), 30*time.Second), nil
	}
	return nil, lastErr
}

// resolver answers a namespace's member through the directory's route,
// asked with the viewer's own ticket (the directory accepts a grant ticket
// for that namespace; the proxy has no credential of its own). Answers are
// kept until a member says moved (Forget) or five minutes pass.
type resolver struct {
	directory string
	replica   string
	inCluster bool
	max       int // PROXY_ROUTE_CACHE_MAX: entries kept; past it the soonest-expiring goes first

	mu     sync.Mutex
	routes map[string]string
	until  map[string]time.Time
}

const (
	routeFor             = 5 * time.Minute
	defaultRouteCacheMax = 4096
)

func (r *resolver) Resolve(ctx context.Context, namespace string, cred upstream.Credential) (string, error) {
	r.mu.Lock()
	if u, ok := r.routes[namespace]; ok && time.Now().Before(r.until[namespace]) {
		r.mu.Unlock()
		return u, nil
	}
	r.mu.Unlock()

	c := &client.Client{Directory: r.directory, HTTP: &http.Client{Transport: &viaTicket{raw: cred.Raw, via: "stream-proxy/" + r.replica}, Timeout: 15 * time.Second}}
	t, err := c.Route(ctx, namespace)
	if err != nil {
		return "", err
	}
	u := t.ReadURL()
	if r.inCluster {
		u = t.InClusterReadURL()
	}
	if u == "" {
		return "", fmt.Errorf("no member serves %s", namespace)
	}
	r.remember(namespace, u)
	return u, nil
}

// remember keeps a namespace's member for routeFor, within max entries:
// expired entries go first, then the one expiring soonest, so the cache
// never grows past the knob however many namespaces pass through.
func (r *resolver) remember(namespace, u string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.max <= 0 {
		r.max = defaultRouteCacheMax
	}
	if _, ok := r.routes[namespace]; !ok && len(r.routes) >= r.max {
		now := time.Now()
		for ns, t := range r.until {
			if !now.Before(t) {
				delete(r.routes, ns)
				delete(r.until, ns)
			}
		}
		for len(r.routes) >= r.max {
			victim, soonest := "", time.Time{}
			for ns, t := range r.until {
				if victim == "" || t.Before(soonest) {
					victim, soonest = ns, t
				}
			}
			delete(r.routes, victim)
			delete(r.until, victim)
		}
	}
	r.routes[namespace], r.until[namespace] = u, time.Now().Add(routeFor)
}

func (r *resolver) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.routes)
}

// Forget drops a namespace's member after it answered moved (S5).
func (r *resolver) Forget(namespace string) {
	r.mu.Lock()
	delete(r.routes, namespace)
	delete(r.until, namespace)
	r.mu.Unlock()
}

// viaTicket signs a directory request with the viewer's ticket.
type viaTicket struct {
	raw string
	via string
}

func (v *viaTicket) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if err := ticket.SignRequest(r, v.raw, nil, time.Now()); err != nil {
		return nil, err
	}
	r.Header.Set(member.ViaHeader, v.via)
	return http.DefaultTransport.RoundTrip(r)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envInt(logger *slog.Logger, key string, def int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		logger.Warn("env value is not a non-negative integer; using the default", "env", key, "value", raw, "default", def)
		return def
	}
	return n
}

func envFloat(logger *slog.Logger, key string, def float64) float64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f < 0 {
		logger.Warn("env value is not a non-negative number; using the default", "env", key, "value", raw, "default", def)
		return def
	}
	return f
}

func splitComma(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envDuration(logger *slog.Logger, key string, def time.Duration) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		logger.Warn("env value is not a duration; using the default", "env", key, "value", raw, "default", def)
		return def
	}
	return d
}
