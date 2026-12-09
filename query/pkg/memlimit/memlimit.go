// Package memlimit divides the query service's container memory between
// DuckDB and the Go runtime.
//
// A query runs in a DuckDB inside the same process as the service. DuckDB
// keeps its buffers and its materialized result under memory_limit and
// answers "Out of Memory Error" when a query passes it. It does not count
// every allocation, and Go has a heap of its own, so the two shares must
// leave headroom under the container limit. Without that headroom the
// container is killed (exit 137) and every query in flight fails.
//
// The shares are fractions of the cgroup limit, so they follow a change of
// the pod limit without a second setting:
//
//	DuckDB memory_limit  DefaultDuckDBFraction (50%) of the limit
//	Go GOMEMLIMIT        DefaultGoFraction (25%) of the limit
//	headroom             the rest: DuckDB's uncounted allocations, stacks,
//	                     the block fill's buffers, page cache
package memlimit

import (
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultDuckDBFraction is DuckDB's share of the container limit.
	DefaultDuckDBFraction = 0.5

	// DefaultGoFraction is the Go runtime's soft limit (GOMEMLIMIT).
	DefaultGoFraction = 0.25

	// minShare is the smallest share either side gets, so a tiny or
	// misread limit cannot set DuckDB to a few kilobytes.
	minShare = 64 << 20

	// unlimited is the threshold over which a cgroup value means "no
	// limit" (cgroup v1 reports a huge number instead of "max").
	unlimited = 1 << 62
)

// cgroupFiles are where the container's memory limit is read: cgroup v2
// first, then v1. A var, so a test can point it at its own files.
var cgroupFiles = []string{
	"/sys/fs/cgroup/memory.max",
	"/sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// ContainerLimit answers the container's memory limit in bytes, or 0 when
// the process runs without one (or the limit cannot be read).
func ContainerLimit() int64 {
	for _, path := range cgroupFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		value := strings.TrimSpace(string(raw))
		if value == "max" {
			return 0
		}

		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 || n >= unlimited {
			return 0
		}

		return n
	}

	return 0
}

// Share answers fraction of limit in bytes, at least minShare, or 0 when
// limit is 0 (no limit: the caller keeps its own default) or fraction is
// outside (0, 1].
func Share(limit int64, fraction float64) int64 {
	if limit <= 0 || fraction <= 0 || fraction > 1 {
		return 0
	}

	share := int64(float64(limit) * fraction)
	if share < minShare {
		return minShare
	}

	return share
}
