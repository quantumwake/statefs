// Command statefs-query is the server-side query service: scope-gated,
// SANDBOXED DuckDB over namespace rows. Hard-isolation posture:
//   - holds NO signing secret and NO database — it validates bearers by
//     asking the directory (/auth/introspect), so a breakout cannot mint
//     or forge a token,
//   - holds ONE credential, CLUSTER_TOKEN: the directory's limited service
//     token (CLUSTER_SERVICE_TOKEN there; the chart's query.clusterToken).
//     It presents it on introspection and on row reads through the Go
//     client. The directory accepts it on its read gate and on
//     introspection only, never on the operator plane, so a breakout that
//     steals it cannot manage the cluster or sign a token,
//   - in-process: statement allowlist + locked DuckDB config (see the
//     service), so untrusted SQL cannot write/attach/read the filesystem,
//   - deployment: non-root, read-only rootfs, all caps dropped, egress
//     restricted to members+directory, gVisor-ready (see the chart).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	access "github.com/quantumwake/statefs/query/pkg/access"
	"github.com/quantumwake/statefs/query/pkg/memlimit"
	"github.com/quantumwake/statefs/query/pkg/query"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	directory := envOr("DIRECTORY_URL", "http://directory:8090")
	port := envOr("PORT", "8091")
	clusterToken := os.Getenv("CLUSTER_TOKEN") // service-to-service (introspect)

	// The query pod holds no signing secret: it validates every bearer by
	// asking the directory, so a compromised pod cannot mint or forge
	// tokens. Its one credential is clusterToken, the directory's limited
	// service token (the read gate and introspection only).
	hc := &http.Client{Timeout: 5 * time.Second}
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		body, _ := json.Marshal(map[string]string{"token": token})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, directory+"/auth/introspect", bytes.NewReader(body))
		if err != nil {
			return nil, false
		}

		req.Header.Set("Content-Type", "application/json")
		clustercred.NewStatic(clusterToken).Attach(req)

		resp, err := hc.Do(req)
		if err != nil {
			return nil, false
		}

		defer resp.Body.Close()
		var out struct {
			Active bool        `json:"active"`
			Claims auth.Claims `json:"claims"`
		}
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || !out.Active {
			return nil, false
		}

		return out.Claims, true
	}

	sdk := client.New(directory, clusterToken, nil)
	sdk.InCluster = true // index calls resolve to members by pod DNS, as the tail fetch does
	svc := query.New(sdk, introspect)
	svc.Timeout = envDuration("QUERY_TIMEOUT", svc.Timeout)
	svc.MaxRows = envInt("QUERY_MAX_ROWS", svc.MaxRows)
	applyMemoryLimits(logger, svc)

	// P14 access layer (opt-in while S-slices drill; the legacy scan path
	// serves when unset and is deleted at S6). QUERY_CACHE_DIR names the
	// block-cache root (a PVC in production).
	if cacheDir := os.Getenv("QUERY_CACHE_DIR"); cacheDir != "" {
		layer, err := access.New(cacheDir, 0, access.ReplicaHash{}, &access.FeedSource{}, query.SDKTail{SDK: sdk})
		if err != nil {
			logger.Error("access layer", "error", err)
			os.Exit(1)
		}

		layer.FetchConcurrency = envInt("QUERY_FETCH_CONCURRENCY", layer.FetchConcurrency)
		layer.FillTimeout = envDuration("QUERY_FILL_TIMEOUT", layer.FillTimeout)
		query.RemoveLeftoverSpill(cacheDir)
		svc.Access = layer
		logger.Info("P14 access layer enabled", "cache", cacheDir, "fetch_concurrency", layer.FetchConcurrency, "fill_timeout", layer.FillTimeout)
	}
	svc.Tenant = os.Getenv("QUERY_TENANT") // "" = shared; set = single-tenant
	// SR-42: queries at once, and the bytes one answer may carry. One at a
	// time is the default because each query is a DuckDB under its own
	// memory_limit against one pod limit.
	svc.MaxConcurrent = envInt("QUERY_MAX_CONCURRENT", 1)
	svc.MaxResultBytes = int64(envInt("QUERY_MAX_RESULT_BYTES", 16<<20))
	// Exports (POST /api/v1/query/export): the Parquet file's size cap
	// (0 = the disk's headroom only) and the time one may take.
	svc.MaxExportBytes = envInt64Zero("QUERY_MAX_EXPORT_BYTES", svc.MaxExportBytes)
	svc.ExportTimeout = envDuration("QUERY_EXPORT_TIMEOUT", svc.ExportTimeout)
	// The legacy scan path keeps its result and spill directories in the
	// temp directory: clear what a killed process left there too.
	query.RemoveLeftoverSpill(os.TempDir())
	svc.TenantClaim = envOr("TENANT_CLAIM", "tenant")

	corsOrigins := parseCORSOrigins(os.Getenv("QUERY_CORS_ORIGINS"))
	srv := &http.Server{Addr: ":" + port, Handler: withCORS(corsOrigins, svc.Handler())}
	go func() {
		logger.Info("statefs-query up (sandboxed)", "port", port, "directory", directory)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("serve", "error", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	<-ctx.Done()
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}

	return def
}

var _ = strings.TrimSpace

// envInt reads an integer from the environment, or answers def.
func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}

	return def
}

// envInt64Zero reads a non-negative integer from the environment, where 0
// is a value of its own (no cap), or answers def.
func envInt64Zero(k string, def int64) int64 {
	v := os.Getenv(k)
	if v == "" {
		return def
	}

	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return def
	}

	return n
}

// envDuration reads a Go duration ("45s", "2m") from the environment, or
// answers def.
func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}

	return def
}

// envFraction reads a fraction in (0, 1] from the environment, or answers
// def.
func envFraction(k string, def float64) float64 {
	if v := os.Getenv(k); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f <= 1 {
			return f
		}
	}

	return def
}

// applyMemoryLimits divides the container's memory between DuckDB and the
// Go runtime (see package memlimit). QUERY_DUCKDB_MEMORY_MB sets DuckDB's
// memory_limit outright; otherwise it is QUERY_DUCKDB_MEMORY_FRACTION of
// the cgroup limit. GOMEMLIMIT, when set, is the Go runtime's own and is
// left alone; otherwise the Go soft limit is QUERY_GO_MEMORY_FRACTION of
// the cgroup limit. Without a cgroup limit DuckDB keeps its 512 MiB
// default and Go has no soft limit.
func applyMemoryLimits(logger *slog.Logger, svc *query.Service) {
	limit := memlimit.ContainerLimit()
	svc.DuckDBMemoryLimit = memlimit.Share(limit, envFraction("QUERY_DUCKDB_MEMORY_FRACTION", memlimit.DefaultDuckDBFraction))
	if mb := envInt("QUERY_DUCKDB_MEMORY_MB", 0); mb > 0 {
		svc.DuckDBMemoryLimit = int64(mb) << 20
	}

	if os.Getenv("GOMEMLIMIT") == "" {
		if share := memlimit.Share(limit, envFraction("QUERY_GO_MEMORY_FRACTION", memlimit.DefaultGoFraction)); share > 0 {
			debug.SetMemoryLimit(share)
		}
	}

	goLimit := debug.SetMemoryLimit(-1) // a negative input reads the limit in force
	logger.Info("memory limits", "container_bytes", limit, "duckdb_memory_limit_bytes", svc.DuckDBMemoryLimit, "go_memory_limit_bytes", goLimit)
}
