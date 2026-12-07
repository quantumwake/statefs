package api_test

import (
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/resources"
)

type fakeDirectoryResources struct {
	sample resources.Resources
	ok     bool
}

func (f fakeDirectoryResources) Latest() (resources.Resources, bool) { return f.sample, f.ok }

// TestClusterMetricsCarriesDirectoryResources proves RFC-0020 §10 step 6:
// GET /api/v1/cluster/metrics gains a top-level "directory" key carrying
// the directory's own sample once a collector is wired in (WithResources)
// — and carries none when it is not, same as before this RFC.
func TestClusterMetricsCarriesDirectoryResources(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	placement := cluster.NewConsistentHash(0)
	router := cluster.NewRouter(dir, reg, placement, discard())

	srv := api.New(router, reg, dir, "", discard())
	srv.WithResources(fakeDirectoryResources{
		ok:     true,
		sample: resources.Resources{SampledAt: time.Now(), Platform: "linux", CPUPercentCore: 7, NumCPU: 4},
	})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/cluster/metrics")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	m := asObj(t, body)
	directory, ok := m["directory"].(map[string]any)
	if !ok {
		t.Fatalf("no directory key in metrics: %+v", m)
	}

	res, ok := directory["resources"].(map[string]any)
	if !ok {
		t.Fatalf("no directory.resources: %+v", directory)
	}

	if res["cpu_percent_core"].(float64) != 7 {
		t.Fatalf("directory.resources.cpu_percent_core = %v, want 7", res["cpu_percent_core"])
	}
}

// TestClusterMetricsOmitsDirectoryWithoutACollector: unchanged behavior
// when nothing calls WithResources (an older build, or the collector
// disabled) — no "directory" key at all.
func TestClusterMetricsOmitsDirectoryWithoutACollector(t *testing.T) {
	h := newHarness(t)
	_, b := h.do("GET", "/api/v1/cluster/metrics", nil)
	m := asObj(t, b)
	if _, ok := m["directory"]; ok {
		t.Fatalf("directory key present without a collector: %+v", m)
	}
}
