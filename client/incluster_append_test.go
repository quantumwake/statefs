package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// inClusterRig is a group seen from inside the cluster. Every member has an
// external address, which is the one server external, and its own in-cluster
// address. A request to external is the fault these tests look for.
type inClusterRig struct {
	t            *testing.T
	external     *httptest.Server
	externalHits atomic.Int32
	routeHits    atomic.Int32
	leaders      []string // the control URL of each route answer; the last one repeats
	client       *Client
}

func newInClusterRig(t *testing.T) *inClusterRig {
	t.Helper()
	r := &inClusterRig{t: t}
	r.external = r.serve(func(w http.ResponseWriter, _ *http.Request) {
		r.externalHits.Add(1)
		http.Error(w, "the external address", http.StatusTeapot)
	})

	answer := func(w http.ResponseWriter, _ *http.Request) {
		n := min(int(r.routeHits.Add(1)), len(r.leaders))
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": r.external.URL,
			"primary": map[string]any{"base_url": r.external.URL, "control_url": r.leaders[n-1]}})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/route/ns", answer)
	mux.HandleFunc("POST /api/v1/cluster/resolve/ns", answer)
	mux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ticket minting not enabled", http.StatusNotFound)
	})

	r.client = New(r.serve(mux.ServeHTTP).URL, "", nil)
	r.client.Bearer = "customer-jwt"
	r.client.InCluster = true
	return r
}

func (r *inClusterRig) serve(h http.HandlerFunc) *httptest.Server {
	srv := httptest.NewServer(h)
	r.t.Cleanup(srv.Close)
	return srv
}

// leader is a member that takes appends and answers a read of two rows.
func (r *inClusterRig) leader() string {
	return r.serve(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
			return
		}

		_, _ = w.Write([]byte(`{"records":[{"i":0},{"i":1}],"total_rows":2}`))
	}).URL
}

// refuser is a member that answers every request with status and body.
func (r *inClusterRig) refuser(status int, body string) string {
	return r.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}).URL
}

func (r *inClusterRig) appendOne() *Appender {
	r.t.Helper()
	app, err := r.client.Appender(context.Background(), "ns")
	if err != nil {
		r.t.Fatalf("appender: %v", err)
	}

	res, err := app.Append(context.Background(), []types.Record{{"a": 1}})
	if err != nil || res.RowCount != 1 {
		r.t.Fatalf("append: %+v, %v", res, err)
	}

	return app
}

func (r *inClusterRig) check(routes int32) {
	r.t.Helper()
	if got := r.externalHits.Load(); got != 0 {
		r.t.Fatalf("the external address got %d requests, want 0", got)
	}

	if got := r.routeHits.Load(); got != routes {
		r.t.Fatalf("the directory was asked %d times, want %d", got, routes)
	}
}

// An Appender starts at the leader's in-cluster address, on the customer
// plane (route) and on the operator plane (resolve).
func TestInClusterAppenderUsesTheControlURL(t *testing.T) {
	for _, token := range []string{"", "cluster-token"} {
		r := newInClusterRig(t)
		r.client.Token = token
		r.leaders = []string{r.leader()}
		r.appendOne()
		r.check(1)
	}
}

// Whatever refusal makes an Appender look for the leader again, it goes to
// the in-cluster address. The 307 names the leader's external address, and
// the cached route that named the old member must not answer again.
func TestInClusterAppenderFollowsTheLeaderInsideTheCluster(t *testing.T) {
	for name, refusal := range map[string]struct {
		status int
		body   string
		cached bool
	}{
		"307 with an external leader":                 {http.StatusTemporaryRedirect, `{"leader_url":"EXTERNAL"}`, false},
		"307 with an external leader, a cached route": {http.StatusTemporaryRedirect, `{"leader_url":"EXTERNAL"}`, true},
		"307 that names nobody":                       {http.StatusTemporaryRedirect, `{}`, false},
		"307 that names nobody, a cached route":       {http.StatusTemporaryRedirect, `{}`, true},
		"421 after a move":                            {http.StatusMisdirectedRequest, `{"code":"wrong_group"}`, false},
		"503":                                         {http.StatusServiceUnavailable, `{}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newInClusterRig(t)
			if refusal.cached {
				r.client.Cache = NewDiskCache(t.TempDir(), "me")
			}

			leader := r.leader()
			r.leaders = []string{r.refuser(refusal.status, strings.ReplaceAll(refusal.body, "EXTERNAL", r.external.URL)), leader}
			start := time.Now()
			app := r.appendOne()
			r.check(2)
			// Without the wait, all five attempts are gone in milliseconds,
			// before the directory knows the new leader. A 421 needs none:
			// the directory changed before the member answered it.
			if took := time.Since(start); refusal.status != http.StatusMisdirectedRequest && took < 300*time.Millisecond {
				t.Fatalf("the directory was asked again after %v, want at least 300ms", took)
			}
			if app.url != leader {
				t.Fatalf("appender url = %s, want %s for the next batches", app.url, leader)
			}
		})
	}
}

// A directory that gives no control URL: the external address is all there is.
func TestInClusterAppenderFallsBackToTheExternalURL(t *testing.T) {
	r := newInClusterRig(t)
	r.leaders = []string{""}
	app, err := r.client.Appender(context.Background(), "ns")
	if err != nil || app.url != r.external.URL {
		t.Fatalf("appender = %+v, %v, want the external address", app, err)
	}
}

// A scan that follows a namespace to another group stays inside the cluster.
func TestInClusterScanFollowsAMoveInsideTheCluster(t *testing.T) {
	r := newInClusterRig(t)
	r.leaders = []string{r.leader()}
	old := r.refuser(http.StatusMisdirectedRequest, `{"code":"wrong_group"}`)
	n, err := r.client.Scan(context.Background(), old, "ns", ScanOptions{End: 2}, func(int64, []types.Record) error { return nil })
	if err != nil || n != 2 {
		t.Fatalf("scan: %d rows, %v", n, err)
	}

	r.check(1)
}

// Events does not follow a move itself: it returns the refusal, and sends
// nothing to another address.
func TestInClusterEventsSendsNothingOutside(t *testing.T) {
	r := newInClusterRig(t)
	r.leaders = []string{r.leader()}
	old := r.refuser(http.StatusMisdirectedRequest, `{"code":"wrong_group"}`)
	_, err := r.client.Events(context.Background(), old, "ns", EventsOptions{}, func(int64, []types.Record) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "421") {
		t.Fatalf("err = %v, want the 421", err)
	}

	r.check(1)
}

// An index call goes to the in-cluster address too.
func TestInClusterIndexCallStaysInsideTheCluster(t *testing.T) {
	r := newInClusterRig(t)
	inside := r.leader()
	r.leaders = []string{inside}
	base, err := r.client.memberBase(context.Background(), "ns")
	if err != nil || base != inside {
		t.Fatalf("base = %q, %v, want %s", base, err, inside)
	}
}
