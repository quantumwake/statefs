// readyz_test.go pins what readiness is: this pod serving, and nothing about the shared store. A
// ping that hangs is reported as "slow" within the handler's own bound and
// the pod stays ready, so a slow database never ejects every replica at
// once; a healthy ping answers without touching the registry.
package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

func TestReadyzReflectsThisPodNotTheSharedStore(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	srv := api.New(cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard()), reg, dir, "", discard())
	srv.AllowPrivateNodes = true
	hung := make(chan struct{})
	srv.Readiness = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-hung:
			return nil
		}
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	hc := ts.Client()
	hc.Timeout = 5 * time.Second // a readiness that hangs past its own bound fails here, not at the test binary's deadline
	get := func() (int, map[string]any) {
		t.Helper()
		resp, err := hc.Get(ts.URL + "/readyz")
		if err != nil {
			t.Fatalf("readiness did not answer: %v (it must say not-ready within its own bound)", err)
		}
		defer resp.Body.Close()
		var m map[string]any
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, m
	}

	t0 := time.Now()
	code, body := get()
	took := time.Since(t0)
	if code != http.StatusOK || body["status"] != "ready" || body["store"] != "slow" {
		t.Fatalf("a hung store ping answered %d %v, want 200 ready with store slow: the pod stays in the Service", code, body)
	}
	if took > 3*time.Second {
		t.Fatalf("readiness took %v; it must answer within its own bound", took)
	}
	close(hung)

	srv.Readiness = func(context.Context) error { return errors.New("connection refused") }
	code, body = get()
	if code != http.StatusOK || body["store"] != "not-ok" {
		t.Fatalf("a failed store ping answered %d %v, want 200 ready with store not-ok", code, body)
	}

	srv.Readiness = func(context.Context) error { return nil }
	code, body = get()
	if code != http.StatusOK || body["status"] != "ready" || body["store"] != "ok" {
		t.Fatalf("healthy: %d %v", code, body)
	}
	if _, listed := body["active_nodes"]; listed {
		t.Fatal("readiness ran the node listing; it must cost a ping and nothing more")
	}
}
