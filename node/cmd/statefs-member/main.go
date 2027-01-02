// Command statefs-member is a runnable group member: a statefs engine and a
// node.Node behind a small HTTP API. It is what goes inside a container —
// one pod per member, several members per group, every group joining one
// directory.
//
// Configuration is environment-first (container convention). Eleven
// variables also have a flag, named in parentheses below (statefs-member -h);
// a flag wins over its variable.
//
// Identity, ports and the directory:
//
//	DIRECTORY_URL  the directory service (required; -directory)
//	GROUP_ID       the replication group to join (required; -group)
//	INSTANCE_ID    this member's unique id (default: hostname — pod name; -id)
//	DATA_DIR       engine storage root (default /data; -data). The folder
//	               must exist and be writable: the member refuses to start
//	               otherwise, and never creates it (checkDataDir)
//	HTTP_PORT      the member's API port (default 8080; -http-port)
//	FEED_PORT      replication feed port (default 9001; -feed-port)
//	ADVERTISE_HOST host peers dial for BOTH ports (default: POD_IP, then
//	               hostname; -advertise)
//	BASE_URL       advertised application URL (default
//	               http://<advertise>:<http-port>; -base-url)
//	CLUSTER_TOKEN  directory control token; also gates /admin/* (empty =
//	               open/dev; -token)
//	RESOURCE_SAMPLE_INTERVAL  RFC-0020 resource sample cadence
//	               (default: the heartbeat interval; "0" = do not sample;
//	               -resource-sample-interval)
//	FEED_IDLE_EVICT  how long a replica's Subscribe stream may ship nothing
//	               before the feed closes it (default 5m; the follower
//	               re-subscribes once new rows arrive); "off", "0" or any
//	               non-positive duration never evicts. An unparseable
//	               value warns and takes the default (-feed-idle-evict)
//	MEMBER_REQUIRE_TICKETS  "true" = refuse to start when the directory
//	               advertises no ticket verify key, instead of serving an
//	               open data plane (default false; the group chart sets it
//	               true unless requireTickets is false)
//	MEMBER_PENDING_DELETE_MAX  the most pending deletes one settings answer
//	               may carry before the member holds them all for an
//	               operator (RFC-0029 I-9; default 25)
//
// Storage, compaction and the S3 tier:
//
//	WAL_SYNC       always|interval|rotate|off (default interval; the engine
//	               library's own default, always, fsyncs every append)
//	WAL_SYNC_INTERVAL  fsync cadence under interval (default 100ms; an
//	               unparseable value keeps the engine default)
//	MAX_ROWS_PER_FILE  rows per block before the active segment seals
//	               (default 0 = the engine default, 50,000)
//	COMPACTION_INTERVAL  compaction scheduler cadence (default 5m; 0 turns
//	               the scheduler off)
//	COMPACTION_MAX_ROWS_PER_FILE  merged-file cap in rows (default 0 = the
//	               compactor default, 500,000)
//	INDEX_OPEN_CONCURRENCY  how many namespaces' index stores may be opening
//	               at once; a first touch over it is refused 503 (PERF-4);
//	               0 = the engine default, 8
//	INDEX_IDLE_CLOSE  how long a namespace's index store may go unused
//	               before the engine's janitor closes it (default 10m; a
//	               later append or lookup reopens it and replays from its
//	               mark); "off", "0" or any non-positive duration never
//	               closes one. An unparseable value warns and takes the
//	               default.
//	S3_BUCKET      turns the S3 tier on (default empty = no tier). May carry
//	               the {group}, {instance} and {ordinal} placeholders
//	S3_PREFIX      key prefix (default statefs/{group}/{instance}; same
//	               placeholders)
//	S3_ENDPOINT    S3-compatible endpoint (default AWS_ENDPOINT_URL)
//	S3_REGION      signing region (default AWS_REGION, then us-east-1)
//	S3_PATH_STYLE  "true" = path-style addressing (default true)
//	AWS_ENDPOINT_URL, AWS_REGION  fallbacks for S3_ENDPOINT and S3_REGION
//	AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY  S3 credentials
//
// Request caps and memory budgets:
//
//	READ_MAX_ROWS  clamps a read's limit (default 4096; 0 disables)
//	READ_MAX_BYTES estimated response-size budget for a read (default 8MiB; 0 disables)
//	APPEND_MAX_BYTES append body byte cap, answers 413 over it (default
//	               8MiB; 0 is not accepted — the default takes its place)
//	APPEND_MAX_ROWS  append row cap, answers 413 over it (default 10000; 0 disables)
//	APPEND_MAX_ROW_BYTES  single-record JSON-encoded byte cap, answers 413
//	               "row_too_large" over it (default 1MiB; 0 disables)
//	BLOCK_LOAD_BUDGET_BYTES  bytes of block data resident in memory at once,
//	               across every in-flight read (default 25% of the cgroup
//	               memory limit, or 512MiB with none; 0 disables)
//	WRITE_BUDGET_BYTES  bytes of UNSEALED data (active+pending WAL segments)
//	               resident at once, summed across every namespace (default
//	               ONE EIGHTH of the cgroup memory limit, or 256MiB with
//	               none — an eighth, not the block-load budget's quarter,
//	               because unsealed bytes cost 2.3x-2.7x their size in heap;
//	               see writeBudgetBytes. 0 is not accepted — the default
//	               takes its place, same as APPEND_MAX_BYTES=0)
//	GOMEMLIMIT     honoured as-is if set; else defaulted to 80% of the
//	               cgroup memory limit when one is known
//
// Admission control (over a ceiling: 429 + Retry-After, never queued):
//
//	MEMBER_READ_CEILING   read requests/s, shared max-min fair across the
//	               identities active now (default 20000; 0 disables)
//	MEMBER_WRITE_CEILING  write requests/s, the same way (default 10000; 0 disables)
//	MEMBER_RATE_PER_IP    flat requests/s per forwarded client IP, ahead of
//	               the ticket check (default 0 = off)
//	MEMBER_TRUSTED_PROXIES  comma-separated CIDRs whose X-Forwarded-For is
//	               believed (default empty)
//	MEMBER_RATE_EXEMPT_IDENTITIES  comma-separated ticket subjects never
//	               charged the ceilings (default empty)
//
// The live tail (RFC-0025):
//
//	MEMBER_EVENTS_MAX_STREAMS  live-tail streams open at once, member-wide
//	               (default 256; 0 leaves the route unregistered, 404)
//	MEMBER_EVENTS_MAX_PER_NAMESPACE  per namespace (default 32; 0 = no per-namespace cap)
//	MEMBER_EVENTS_MAX_PER_IDENTITY  live tails ONE verified ticket subject
//	               may hold at once (default 64; 0 = unbounded). The gate's
//	               fair-share ceiling bounds a caller's request RATE, which a
//	               minutes-long stream barely registers on — this bounds what
//	               it HOLDS, so one identity cannot starve other tenants
//	MEMBER_EVENTS_MAX_PER_TENANT  live tails one tenant may hold at once
//	               (default three quarters of the configured member-wide cap; 0 = unbounded)
//	MEMBER_EVENTS_WRITE_TIMEOUT  a reader slower than this is dropped (default 10s)
//	MEMBER_EVENTS_HEARTBEAT  idle `head` event cadence (default 15s)
//	MEMBER_EVENTS_MAX_LIFE  the longest a stream may live where there is no
//	               ticket expiry to honour — an open data plane (default 5m,
//	               the ticket TTL). With a ticket, the ticket is shorter
//	MEMBER_EVENTS_SNDBUF  SO_SNDBUF for a tail's connection, set member-side
//	               (default 64 KiB; 0 leaves the kernel's): bounds the kernel
//	               memory a dead reader can hold, so the write deadline fires
//	               once it is full on Linux too (RFC-0025 I-5)
//	MEMBER_EVENTS_BATCH_BYTES  most bytes one tail batch may gather, apart
//	               from READ_MAX_BYTES (default 1 MiB; 0 is not accepted).
//	               A page still returns at least one row.
//	BLOCK_LOAD_IDENTITY_SHARE_BYTES  most of the block-load budget one
//	               identity may hold in tail batches (default one eighth; 0
//	               is not accepted)
//	BLOCK_LOAD_TENANT_SHARE_BYTES  the same for one tenant (default one quarter)
//	WRITE_IDENTITY_SHARE_BYTES  most unsealed bytes one identity may hold
//	               (default two segment maxima plus one append, clamped to
//	               the write budget; 0 is not accepted)
//	WRITE_TENANT_SHARE_BYTES  the same for one tenant (default one half).
//	               The bound applies while another tenant holds unsealed
//	               bytes. One tenant alone may use the whole write budget.
//
// The API mirrors the door's answers honestly. The data plane checks the
// per-request ticket when the directory advertises a verify key:
//
//	POST /api/v1/state/{ns}          append a JSON array of records; when
//	                                 this member is not the leader the
//	                                 answer is 307 with the leader's URL
//	                                 (or 503 re-resolve)
//	GET  /api/v1/state/{ns}          read rows (?offset=&limit=)
//	GET  /api/v1/state/{ns}/rows     positions to records (?positions=)
//	GET  /api/v1/state/{ns}/events   live tail, text/event-stream (RFC-0025)
//	GET  /api/v1/index/{ns}          per-index state (RFC-0018 §2)
//	GET  /api/v1/index/{ns}/{name}/postings   key lookup, paged
//	GET  /api/v1/index/{ns}/{name}/range      range lookup, paged
//	POST /api/v1/index/{ns}/{name}/search     vector nearest-neighbour
//	GET  /status                     role, door, term, lease, sizes
//	GET  /health                     liveness
//	GET  /api/v1/version             this binary and the statefs module
//
// The admin surface takes CLUSTER_TOKEN (empty = open); the directory's
// fanout is its caller:
//
//	POST   /admin/switchover          leader-driven handover to {"candidate"}
//	DELETE /admin/namespace/{ns}      delete a namespace on this member
//	POST   /admin/durability/{ns}     set the durability floor, {"mode"}
//	POST   /admin/cordon/{ns}         freeze or unfreeze writes, {"cordoned"}
//	POST   /admin/transfer/prepare/{ns}  seal the tail, answer the head (move or clone)
//	POST   /admin/transfer/import/{ns}   copy a namespace from a source leader's feed
//	POST   /admin/transfer/release/{ns}  lift a transfer's freeze and importing mark
//	POST   /admin/compact             run a compaction pass now, every namespace
//	POST   /admin/compact/{ns}        run a compaction pass now, one namespace
//	POST   /admin/indexes/{ns}        declare the namespace's indexes (P15 §1)
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/tier"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/admit"
	"github.com/quantumwake/statefs/pkg/buildinfo"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/resources"
	"github.com/quantumwake/statefs/pkg/ticket"
)

func main() {
	// Environment-first configuration; flags override for local runs.
	directoryURL := flag.String("directory", envOr("DIRECTORY_URL", ""), "directory service URL")
	groupID := flag.String("group", envOr("GROUP_ID", ""), "replication group to join")
	instanceID := flag.String("id", envOr("INSTANCE_ID", hostname()), "this member's unique id")
	dataDir := flag.String("data", envOr("DATA_DIR", "/data"), "engine storage root")
	httpPort := flag.String("http-port", envOr("HTTP_PORT", "8080"), "member API port")
	feedPort := flag.String("feed-port", envOr("FEED_PORT", "9001"), "replication feed port")
	advertise := flag.String("advertise", envOr("ADVERTISE_HOST", envOr("POD_IP", hostname())), "host peers dial")
	baseURL := flag.String("base-url", envOr("BASE_URL", ""), "advertised application URL (default http://<advertise>:<http-port>)")
	token := flag.String("token", envOr("CLUSTER_TOKEN", ""), "directory control token")
	resourceInterval := flag.String("resource-sample-interval", envOr("RESOURCE_SAMPLE_INTERVAL", ""),
		"RFC-0020 resource sample cadence (default: the heartbeat interval; \"0\" disables sampling)")
	idleEvict := flag.String("feed-idle-evict", envOr("FEED_IDLE_EVICT", ""),
		"how long an idle replica Subscribe stream may run before it is closed (default "+
			node.DefaultFeedIdleEvict.String()+"; \"off\", \"0\" or any non-positive duration never evicts)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx0, cancel0 := context.WithTimeout(context.Background(), 30*time.Second) // boot-time probes (S3 HeadBucket)
	defer cancel0()
	if *directoryURL == "" || *groupID == "" {
		fail(logger, "config", fmt.Errorf("DIRECTORY_URL and GROUP_ID are required"))
	}
	if err := checkDataDir(*dataDir); err != nil {
		fail(logger, "config", err)
	}

	// GOMEMLIMIT (a coarse backstop under the block-load budget below: even
	// a load the budget admits should not push the process past its
	// container limit) and BLOCK_LOAD_BUDGET_BYTES both want to know the
	// cgroup memory limit, so it is read once and shared.
	cgroupLimitBytes, cgroupOK := resources.CgroupMemoryLimit()
	applyGoMemLimit(logger, cgroupLimitBytes, cgroupOK)

	// 1. Storage: the engine, WAL on, group-member retention posture.
	engineConfig := engine.DefaultConfig()
	engineConfig.LocalPath = filepath.Join(*dataDir, "blocks")
	engineConfig.ManifestPath = filepath.Join(*dataDir, "statefs.db")
	// RFC-0029 C3 step 8: failed S3 deletes are retried from this file. It
	// sits beside blocks/, never inside it: a namespace named
	// ".pending-tier-deletes" would otherwise delete it with its own root.
	engineConfig.PendingTierDeletesPath = filepath.Join(*dataDir, "pending-tier-deletes")
	engineConfig.WALEnabled = true
	engineConfig.WALRetainUnacked = true
	engineConfig.BlockLoadBudgetBytes = blockLoadBudgetBytes(logger, cgroupLimitBytes, cgroupOK)

	// APPEND_MAX_BYTES is resolved here (ahead of memberCaps, below) because
	// the write budget (RFC-0022 D-M8) must be at least one append's worth
	// of bytes — a budget an append could never fit under would refuse
	// every append outright — and the engine needs its final value before
	// NewEngine runs. The append body cap is the one cap 0 cannot disable:
	// the body is read whole BEFORE the ticket check (the MAC binds its
	// bytes), so an unbounded body is memory any unauthenticated caller can
	// make the member hold, and http.MaxBytesReader reads a literal 0 as
	// "refuse every body".
	appendMaxBytes := envInt64(logger, "APPEND_MAX_BYTES", appendMaxBytesDefault)
	if appendMaxBytes == 0 {
		logger.Warn("APPEND_MAX_BYTES=0 is not accepted (the append body is always bounded); using the default",
			"default", int64(appendMaxBytesDefault))
		appendMaxBytes = appendMaxBytesDefault
	}
	engineConfig.WriteBudgetBytes = writeBudgetBytes(logger, cgroupLimitBytes, cgroupOK, appendMaxBytes)
	engineConfig.BlockLoadIdentityShareBytes = shareBytes(logger, "BLOCK_LOAD_IDENTITY_SHARE_BYTES", engineConfig.BlockLoadBudgetBytes, 8)
	engineConfig.BlockLoadTenantShareBytes = shareBytes(logger, "BLOCK_LOAD_TENANT_SHARE_BYTES", engineConfig.BlockLoadBudgetBytes, 4)
	segmentMax := engineConfig.SegmentMaxBytes
	if segmentMax <= 0 {
		segmentMax = engine.DefaultConfig().SegmentMaxBytes
	}
	engineConfig.WriteIdentityShareBytes = shareBytesOr(logger, "WRITE_IDENTITY_SHARE_BYTES", engineConfig.WriteBudgetBytes,
		writeIdentityShareDefault(engineConfig.WriteBudgetBytes, segmentMax, appendMaxBytes))
	engineConfig.WriteTenantShareBytes = writeTenantShareBytes(logger, engineConfig)

	// Members default to interval fsync: the engine default ("always")
	// fsyncs EVERY append — leaders and every follower replica-apply —
	// which caps replication throughput far below ingest under load.
	// Group members' durability story is replication itself; a bounded
	// sync interval is the deliberate trade. Override with WAL_SYNC.
	engineConfig.WALSync = envOr("WAL_SYNC", "interval")
	if d, err := time.ParseDuration(envOr("WAL_SYNC_INTERVAL", "100ms")); err == nil {
		engineConfig.WALSyncInterval = d
	}

	// Compaction: members run the scheduler (the engine library default is
	// manual). COMPACTION_INTERVAL=0 turns it off.
	if d, err := time.ParseDuration(envOr("COMPACTION_INTERVAL", "5m")); err == nil {
		engineConfig.Compaction.Interval = d
	}

	// Merged-file cap in rows (default 500k = ten rotation-sized blocks).
	if n, err := strconv.Atoi(envOr("COMPACTION_MAX_ROWS_PER_FILE", "0")); err == nil && n > 0 {
		engineConfig.Compaction.MaxRowsPerFile = n
	}

	// Rows per block before the active segment rotates and seals (the
	// engine default is 50,000; see engine.DefaultConfig for the cost).
	if n, err := strconv.Atoi(envOr("MAX_ROWS_PER_FILE", "0")); err == nil && n > 0 {
		engineConfig.MaxRowsPerFile = n
	}

	// RFC-0018 §12: closes a namespace's index store after it goes unused,
	// freeing the Pebble memtable, goroutines, and fds it holds; a later
	// append or lookup reopens it and replays from its mark.
	engineConfig.IndexIdleClose = indexIdleClose(logger, envOr("INDEX_IDLE_CLOSE", ""))
	// PERF-4: how many namespaces' index stores may open at once; a first
	// touch over it is refused 503 + Retry-After, never queued. 0 = the
	// engine's default (8).
	engineConfig.IndexOpenConcurrency = envInt(logger, "INDEX_OPEN_CONCURRENCY", 0)
	// The background index build (pkg/index build.go): the backlog an
	// index open replays before it returns, how many builds run at once,
	// and the rows per second they read together. 0 = the engine's
	// defaults (16,384 rows; 2 builds; 50,000 rows/s).
	engineConfig.IndexSyncBuildRows = envInt(logger, "INDEX_SYNC_BUILD_ROWS", 0)
	engineConfig.IndexBuildConcurrency = envInt(logger, "INDEX_BUILD_CONCURRENCY", 0)
	engineConfig.IndexBuildRowsPerSecond = envInt(logger, "INDEX_BUILD_ROWS_PER_SECOND", 0)

	eng, err := engine.NewEngine(engineConfig, logger)
	if err != nil {
		fail(logger, "engine", err)
	}

	defer eng.Close()

	// S3 tier (compacted blocks offload; reads come back through the disk
	// cache). Every member — leader or replica — offloads its OWN blocks
	// under its OWN prefix: roles move on failover, instance ids do not,
	// so keys stay addressable for the life of the volume. Placeholders:
	// {group} {instance} {ordinal}. A bucket per member works the same way
	// (S3_BUCKET may carry the placeholders too).
	var tierInfo *cluster.TierInfo // reported on every heartbeat when the tier is on
	if bucket := os.Getenv("S3_BUCKET"); bucket != "" {
		expand := func(s string) string {
			r := strings.NewReplacer("{group}", *groupID, "{instance}", *instanceID, "{ordinal}", ordinalOf(*instanceID))
			return r.Replace(s)
		}

		s3Tier, err := tier.OpenS3(ctx0, tier.S3Options{
			Bucket:    expand(bucket),
			Prefix:    strings.TrimSuffix(expand(envOr("S3_PREFIX", "statefs/{group}/{instance}")), "/") + "/",
			Endpoint:  envOr("S3_ENDPOINT", os.Getenv("AWS_ENDPOINT_URL")),
			Region:    envOr("S3_REGION", envOr("AWS_REGION", "us-east-1")),
			AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
			SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			PathStyle: envOr("S3_PATH_STYLE", "true") == "true",
		})
		if err != nil {
			fail(logger, "s3 tier", err)
		}

		eng.WithS3(s3Tier)
		tierInfo = &cluster.TierInfo{Bucket: expand(bucket), Prefix: expand(envOr("S3_PREFIX", "statefs/{group}/{instance}")), Endpoint: envOr("S3_ENDPOINT", os.Getenv("AWS_ENDPOINT_URL"))}
		logger.Info("s3 tier enabled", "bucket", tierInfo.Bucket, "prefix", tierInfo.Prefix, "endpoint", tierInfo.Endpoint)
	}

	// What the console shows per member: compaction stats + tier.
	maintenance := func() cluster.Maintenance {
		st := eng.CompactionStats()
		info := cluster.CompactionInfo{Scheduled: st.Scheduled, Interval: st.Interval, OffloadS3: st.OffloadS3, Runs: st.Runs,
			LastTook: st.LastTook, LastError: st.LastError, Namespaces: st.Namespaces}
		if !st.LastRun.IsZero() {
			t := st.LastRun
			info.LastRun = &t
		}

		return cluster.Maintenance{Compaction: info, Tier: tierInfo}
	}

	// 2. The member: engine + directory client in; doors, leases, redirects,
	//    rejoin — all handled by the node.
	if *baseURL == "" {
		*baseURL = "http://" + *advertise + ":" + *httpPort
	}

	// Read rate (reads per second, not only writes): one meter for this
	// process's life, wired into both the heartbeat (node.Config.Reads) and the read handlers below — the same counters
	// feed both.
	reads := &node.ReadMeter{}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Data-plane auth (RFC-0011): the directory advertises the ticket
	// verify key when minting is enabled; a member that sees one ENFORCES
	// tickets on append/scan. No key advertised (dev rigs, identity off)
	// = open data plane, unless MEMBER_REQUIRE_TICKETS is true: then the
	// member refuses to start (requireTickets). Fetched BEFORE node.New:
	// the same key checks the directory's signed pending deletes
	// (RFC-0029 I-10) from the member's first settings pull, so it is
	// fetched once.
	required, err := ticketsRequired(os.Getenv("MEMBER_REQUIRE_TICKETS"))
	if err != nil {
		fail(logger, "MEMBER_REQUIRE_TICKETS", err)
	}

	verifier, err := fetchVerifier(ctx, *directoryURL, logger)
	if err == nil {
		err = requireTickets(verifier, required)
	}
	if err != nil {
		fail(logger, "ticket pubkey fetch", err)
	}
	if verifier == nil {
		logger.Warn("data plane runs OPEN: appends and scans need no ticket (MEMBER_REQUIRE_TICKETS=false)")
	}

	member, err := node.New(node.Config{
		GroupID:                *groupID,
		InstanceID:             *instanceID,
		BaseURL:                *baseURL,
		ControlURL:             "http://" + *advertise + ":" + *httpPort, // in-cluster: switchover + bootstrap reads
		GRPCAddr:               *advertise + ":" + *feedPort,
		FeedListen:             ":" + *feedPort,
		Engine:                 eng,
		Directory:              directory.New(*directoryURL, *token, nil),
		Maintenance:            maintenance,
		DataDir:                *dataDir, // RFC-0020: the resource collector's disk reading
		ResourceSampleInterval: resourceSampleInterval(logger, *resourceInterval),
		FeedIdleEvict:          feedIdleEvict(logger, *idleEvict),
		Reads:                  reads,
		PendingDeleteKey:       verifier.PublicKey(),
		PendingDeleteMax:       envInt(logger, "MEMBER_PENDING_DELETE_MAX", node.DefaultPendingDeleteMax),
	})
	if err != nil {
		fail(logger, "node", err)
	}

	if err := member.Start(ctx); err != nil {
		fail(logger, "start (directory reachable?)", err)
	}

	defer member.Close()
	logger.Info("member up", "group", *groupID, "instance", *instanceID,
		"base_url", *baseURL, "feed", *advertise+":"+*feedPort, "directory", *directoryURL)

	// Request caps (2026-09-18 incident): fixed, member-wide, identical on
	// every member; a future per-namespace limit is out of scope. See
	// memberCaps (state_routes.go) for what each one bounds. AppendMaxBytes
	// was already resolved above (engineConfig.WriteBudgetBytes needed its
	// final value before NewEngine ran).
	caps := memberCaps{
		ReadMaxRows:       envInt64(logger, "READ_MAX_ROWS", readMaxRowsDefault),
		ReadMaxBytes:      envInt64(logger, "READ_MAX_BYTES", readMaxBytesDefault),
		AppendMaxBytes:    appendMaxBytes,
		AppendMaxRows:     envInt(logger, "APPEND_MAX_ROWS", appendMaxRowsDefault),
		AppendMaxRowBytes: envInt64(logger, "APPEND_MAX_ROW_BYTES", appendMaxRowBytesDefault),
	}
	events := eventsTailCaps(logger)
	events.WriteTimeout = envDurationOr(logger, "MEMBER_EVENTS_WRITE_TIMEOUT", events.WriteTimeout)
	events.Heartbeat = envDurationOr(logger, "MEMBER_EVENTS_HEARTBEAT", events.Heartbeat)
	events.MaxLife = envDurationOr(logger, "MEMBER_EVENTS_MAX_LIFE", events.MaxLife)
	events.SendBuffer = envInt(logger, "MEMBER_EVENTS_SNDBUF", events.SendBuffer)
	events.BatchBytes = eventsBatchBytes(logger, events.BatchBytes)
	logger.Info("request caps in force",
		"read_max_rows", caps.ReadMaxRows, "read_max_bytes", caps.ReadMaxBytes,
		"events_max_streams", events.MaxStreams, "events_max_per_namespace", events.MaxPerNamespace,
		"events_max_per_identity", events.MaxPerIdentity, "events_max_per_tenant", events.MaxPerTenant,
		"events_batch_bytes", events.BatchBytes,
		"append_max_bytes", caps.AppendMaxBytes, "append_max_rows", caps.AppendMaxRows,
		"append_max_row_bytes", caps.AppendMaxRowBytes,
		"block_load_budget_bytes", engineConfig.BlockLoadBudgetBytes,
		"block_load_identity_share_bytes", engineConfig.BlockLoadIdentityShareBytes,
		"block_load_tenant_share_bytes", engineConfig.BlockLoadTenantShareBytes,
		"write_budget_bytes", engineConfig.WriteBudgetBytes,
		"write_identity_share_bytes", engineConfig.WriteIdentityShareBytes,
		"write_tenant_share_bytes", engineConfig.WriteTenantShareBytes)

	// 3. The member's own API.
	// Admission control: the member has a read and a
	// write ceiling, and each is shared MAX-MIN-FAIR across the identities
	// active right now — one identity alone may use the whole ceiling, and
	// each new identity splits it. Keyed by the VERIFIED ticket subject, so
	// one user's own fleet of sessions is not throttled ahead of a stranger
	// and a forged ticket cannot dodge it. Platform identities
	// (MEMBER_RATE_EXEMPT_IDENTITIES, e.g. the cluster seat and the app) are
	// exempt. A coarse per-forwarded-IP flat cap (MEMBER_RATE_PER_IP, off
	// unless set) sits in front for unauthenticated volume; it trusts
	// X-Forwarded-For only from MEMBER_TRUSTED_PROXIES. Over any ceiling:
	// 429 + Retry-After, never queued.
	readLimiter := admit.New(admit.Config{Ceiling: envFloat(logger, "MEMBER_READ_CEILING", defaultReadCeiling)})
	writeLimiter := admit.New(admit.Config{Ceiling: envFloat(logger, "MEMBER_WRITE_CEILING", defaultWriteCeiling)})
	ipLimiter := admit.New(admit.Config{Rate: envFloat(logger, "MEMBER_RATE_PER_IP", 0)})
	proxies, perr := admit.ParseTrustedProxies(splitComma(os.Getenv("MEMBER_TRUSTED_PROXIES")))
	if perr != nil {
		logger.Warn("some MEMBER_TRUSTED_PROXIES were unparseable and skipped", "error", perr)
	}
	exempt := identitySet(splitComma(os.Getenv("MEMBER_RATE_EXEMPT_IDENTITIES")))
	admitCounter := &admissionCounter{}
	startAdmissionSweeps(ctx, readLimiter, writeLimiter, ipLimiter)
	logAdmission(logger, "member", readLimiter, writeLimiter, ipLimiter)

	srv := &http.Server{
		Addr:              ":" + *httpPort,
		Handler:           apiHandler(member, eng, logger, *token, verifier, caps, admission{read: readLimiter, write: writeLimiter, ip: ipLimiter, proxies: proxies, exempt: exempt, counter: admitCounter}, reads, events),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext:       TailConnContext, // a tail bounds its own socket send buffer (events.go)
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")

	// Graceful handoff: a LEADER being restarted (deploys, node drains)
	// hands leadership to a live replica BEFORE exiting — a sub-second
	// switchover instead of a reaped failover with its term churn and
	// dead-timer outage window. Best effort: if it fails, the reaper's
	// failover path covers it like any crash.
	if member.Role() == node.RolePrimary {
		handoffCtx, cancelHandoff := context.WithTimeout(context.Background(), 15*time.Second)
		if view, err := directory.New(*directoryURL, *token, nil).Group(handoffCtx, *groupID); err == nil {
			for _, in := range view.Instances {
				if in.Role == "REPLICA" && in.Status == "ACTIVE" {
					if err := member.Switchover(handoffCtx, in.ID); err == nil {
						logger.Info("leadership handed off before shutdown", "to", in.ID)
					} else {
						logger.Warn("shutdown handoff failed; reaper will fail over", "error", err)
					}

					break
				}
			}
		}

		cancelHandoff()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// fetchVerifier asks the directory for the ticket verify key. An
// explicit "not enabled" (404) means an OPEN data plane; transient
// errors retry, then fail startup — a member must never silently run
// open because the directory blipped.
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

		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimRight(directoryURL, "/")+"/auth/ticket/pubkey", nil)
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
			logger.Warn("directory advertises no ticket key")
			return nil, nil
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

		logger.Info("data-plane ticket enforcement ON (verify key fetched from directory)")
		return ticket.NewVerifier(ed25519.PublicKey(pub), ticket.DefaultSkew), nil
	}

	return nil, lastErr
}

// requireTickets is the wall behind fetchVerifier. A 404 from the directory
// means an open data plane, and the key is asked for over plain HTTP, so
// anything on the cluster network that can answer as the directory (or a
// directory deployed without its vault key) would open every tenant's
// namespaces to callers with no ticket. With required set, a member that
// gets no verify key does not start.
func requireTickets(verifier *ticket.Verifier, required bool) error {
	if !required || verifier != nil {
		return nil
	}

	return errors.New("MEMBER_REQUIRE_TICKETS is set and the directory advertised no ticket key; " +
		"refusing to run an open data plane (give the directory its vault key, or set " +
		"MEMBER_REQUIRE_TICKETS=false on a dev rig that runs without tickets)")
}

// ticketsRequired parses MEMBER_REQUIRE_TICKETS. Unset is false (the open
// default a dev rig relies on); a value that does not parse fails startup
// rather than fall back to open, so a typo never runs a member open.
func ticketsRequired(raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}

	required, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("MEMBER_REQUIRE_TICKETS=%q is not a boolean", raw)
	}

	return required, nil
}

// apiHandler builds the member's HTTP surface.
//
//	adminToken -- gates /admin/* (empty = open, dev rigs)
//	verifier   -- nil = open data plane; else append/scan REQUIRE tickets
//	caps       -- the read/append request caps (2026-09-18 incident);
//	              see memberCaps (state_routes.go)
func apiHandler(member *node.Node, eng *engine.Engine, logger *slog.Logger, adminToken string, verifier *ticket.Verifier, caps memberCaps, adm admission, reads *node.ReadMeter, events eventsCaps) http.Handler {
	// One gate for every ticket-checked route on this member — the
	// verifier plus D-A9's per-tenant origin narrowing, inseparable so a
	// route cannot take one without the other (ticketgate.go).
	gate := newTicketGate(verifier, member, adm)
	mux := http.NewServeMux()
	var streams *streamSlots // set by registerEventsRoute below; nil (0 open) while the route is disabled

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/v1/version", versionHandler)

	// Status: what the dashboard (and kubectl) wants to see.
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		st := member.Status()
		sizes, _ := eng.NamespaceSizes(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"role":                  st.Role.String(),
			"door":                  st.Door.String(),
			"term":                  st.Term,
			"lease_remaining":       st.LeaseRemaining.Seconds(),
			"in_flight":             st.InFlight,
			"sizes":                 sizes,
			"compaction":            eng.CompactionStats(),
			"write_budget":          eng.WriteBudgetStats(), // RFC-0022 D-M8: how full it is, and what was refused
			"damaged_wal_files":     eng.DamagedWALFiles(),  // above zero: an operator must act (docs/guides/damaged-wal-file.md)
			"row_faults":            eng.RowFaults(),        // any above zero: blocks with missing, doubled or displaced rows (the log has the names)
			"settings_version":      st.SettingsVersion,
			"rate_limited_total":    adm.counter.total(),
			"event_streams":         streams.open(), // RFC-0025 live tails open now (0 with the route disabled)
			"event_stream_refusals": streams.refusals(),
			"settings_refused":      st.SettingsRefused,
			// RFC-0029: the last settings answer's pending deletes. Held or
			// refused above zero means an operator must look; the hold
			// reason says why ("no key", "clock", "over cap").
			"pending_deletes_applied":     st.PendingDeletesApplied,
			"pending_deletes_held":        st.PendingDeletesHeld,
			"pending_deletes_refused":     st.PendingDeletesRefused,
			"pending_deletes_hold_reason": st.PendingDeletesHoldReason,
			"pending_tier_deletes":        st.PendingTierDeletes, // RFC-0029 C3 step 8: failed S3 deletes awaiting retry
			"resources":                   st.Resources,          // RFC-0020 Q6: the last collected sample, whatever its age
			// D4-14 / RFC-0024: the namespace-update backlog telemetry
			// RFC-0024 describes — see Node.Status's own doc
			// comment for what zero means.
			"updates_pending":            st.UpdatesPending,
			"updates_oldest_age_seconds": st.UpdatesOldestAge.Seconds(),
			// Open replica Subscribe streams — how an operator sees that
			// FEED_IDLE_EVICT is actually ending quiet ones (RFC-0018 §12).
			"feed_streams": st.FeedStreams,
			// How many namespaces have an open index store right now, and
			// how many times the janitor has closed one for idleness —
			// the operator-visible proof that INDEX_IDLE_CLOSE is working
			// (RFC-0018 §12).
			"index_stores_open": st.IndexStoresOpen,
			"index_idle_closes": st.IndexIdleCloses,
			// the read-rate mirror of written_total's own ingest
			// visibility — zero when this member is not counting reads
			// (node.Config.Reads nil) or has genuinely served none yet.
			"read_requests_total": st.ReadRequestsTotal,
			"read_rows_total":     st.ReadRowsTotal,
		})
	})

	// Append + read: memberCaps (state_routes.go) bounds both
	// (2026-09-18 incident) — the full route bodies live there now.
	registerStateRoutes(mux, member, eng, gate, caps, reads)
	streams = registerEventsRoute(mux, eng, gate, caps, events, reads, func() bool { return member.Role() == node.RolePrimary })

	// Switchover: the LEADER-DRIVEN handover — drain to mark-equality,
	// then promote. Zero loss by construction; a non-leader answers 409.
	// The directory's promote endpoint calls this first, so the console's
	// "make primary" is a real switchover, not a drainless CAS.
	// adminOK gates the member's control surface: with a token configured,
	// every /admin/* caller must present it (the directory's fanout does).
	// An empty token (dev rigs) leaves the surface open — the ingress is
	// what keeps /admin off the public internet either way.
	admin := clustercred.NewStatic(adminToken)
	adminOK := func(w http.ResponseWriter, r *http.Request) bool {
		if admin.Verify(r) {
			return true
		}

		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid cluster token"})
		return false
	}

	mux.HandleFunc("POST /admin/switchover", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		var req struct {
			Candidate string `json:"candidate"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.Candidate == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "candidate is required"})
			return
		}

		// Generous budget: the drain must ship the candidate's whole
		// backlog first, and a lagging candidate can need minutes. The
		// directory's client timeout is set ABOVE this so the chain never
		// gives up before the member does.
		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		if err := member.Switchover(ctx, req.Candidate); err != nil {
			if errors.Is(err, node.ErrNotPrimary) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "not the leader"})
				return
			}

			// An ABORT (deadline mid-drain) is not a refusal: the door
			// reopened, we still lead, and a retry once the candidate is
			// closer will succeed. 503 tells the directory to label it
			// honestly instead of "the leader said no".
			if errors.Is(err, context.DeadlineExceeded) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "switchover aborted: the drain did not complete in time (candidate too far behind); leadership resumed — retry when the candidate has caught up"})
				return
			}

			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w, http.StatusOK, map[string]string{"status": "switched", "to": req.Candidate})
	})

	// Namespace teardown: the directory fans this out to every member on
	// DELETE /api/v1/cluster/namespaces/{ns} (the feed does not replicate
	// deletes yet). Engine delete = WAL + blocks + manifest + metering.
	mux.HandleFunc("DELETE /admin/namespace/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		ns := r.PathValue("ns")
		if err := eng.DeleteNamespace(r.Context(), ns); err != nil {
			if errors.Is(err, engine.ErrInvalidNamespace) {
				writeEngineError(w, err)
				return
			}

			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		member.SetCordon(ns, false)
		logger.Info("namespace deleted (directory fanout)", "namespace", ns)
		writeJSON(w, http.StatusOK, map[string]string{"deleted": ns})
	})

	// Durability floor push (directory fanout, RFC-0005 §11). This and
	// the member's settings pull (RFC-0018 §10) are the two writers of
	// this namespace's floor; both go through member.SetDurability, the
	// node's one setter.
	mux.HandleFunc("POST /admin/durability/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		var req struct {
			Mode string `json:"mode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {mode}"})
			return
		}

		ns := r.PathValue("ns")
		member.SetDurability(ns, req.Mode)
		logger.Info("durability floor updated", "namespace", ns, "mode", req.Mode)
		writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "durability": req.Mode})
	})

	// Compaction: run a pass now (all namespaces, or one). The scheduler
	// keeps running regardless; this is the operator's "don't wait".
	mux.HandleFunc("POST /admin/compact", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		err := eng.CompactAll(r.Context())
		out := map[string]any{"compaction": eng.CompactionStats()}
		if err != nil {
			out["error"] = err.Error()
		}

		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /admin/compact/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		ns := r.PathValue("ns")
		out := map[string]any{"namespace": ns}
		if err := eng.Compact(r.Context(), ns); err != nil {
			if errors.Is(err, engine.ErrInvalidNamespace) {
				writeEngineError(w, err)
				return
			}

			out["error"] = err.Error()
		}

		writeJSON(w, http.StatusOK, out)
	})

	// Write freeze push (directory cordon fanout). This and the member's
	// settings pull (RFC-0018 §10) are the two writers of this
	// namespace's freeze; both go through member.SetCordon, the node's
	// one setter.
	mux.HandleFunc("POST /admin/cordon/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		var req struct {
			Cordoned bool `json:"cordoned"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {cordoned}"})
			return
		}

		ns := r.PathValue("ns")
		member.SetCordon(ns, req.Cordoned)

		logger.Info("cordon updated", "namespace", ns, "cordoned", req.Cordoned)
		writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "cordoned": req.Cordoned})
	})

	// Move a namespace to another group (RFC-0036 §5.2): prepare on the
	// source leader, import on the target leader.
	registerTransferRoutes(mux, newTransferDeps(member, eng), adminToken)

	// Index read surface + positions-to-rows (RFC-0018 §2): same read
	// ticket as scan, above. Shares the read row cap with GET
	// /api/v1/state/{ns} above (memberCaps.ReadMaxRows) — see
	// index_routes.go for what each of these already bounded before it.
	registerIndexRoutes(mux, eng, gate, caps.ReadMaxRows, reads)

	// Index declarations (P15 §1, directory fanout): admin-gated the same
	// way as durability and cordon, above.
	registerDeclarationRoutes(mux, eng, logger, adminToken)
	registerSchemaRoute(mux, eng, adminToken)

	// CORS (RFC-0019 §15.5, D-A9): the settings pull's own allowlist, read
	// per request — see node.CORS. Wraps the WHOLE mux so the preflight
	// is answered before any route (and any ticket check) runs.
	// Admission control is outermost, ahead of CORS and the ticket
	// verify: a flood is refused before it costs the member anything but
	// the limiter's O(1) bucket. Liveness probes are never metered.
	return admit.Middleware(adm.ip, adm.ipKey, node.CORS(member)(mux))
}

func versionHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildinfo.Current())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func queryInt(r *http.Request, key string, def int64) int64 {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}

	return def
}

// ordinalOf answers the StatefulSet ordinal from an instance id
// (ns.group-a-2 → "2"); "" when the id does not end in -N.
func ordinalOf(instanceID string) string {
	i := strings.LastIndex(instanceID, "-")
	if i < 0 || i == len(instanceID)-1 {
		return ""
	}

	for _, c := range instanceID[i+1:] {
		if c < '0' || c > '9' {
			return ""
		}
	}

	return instanceID[i+1:]
}

// resourceSampleInterval translates RESOURCE_SAMPLE_INTERVAL into the
// node config's cadence (RFC-0020 Q1). Empty means "unset" — the node
// defaults it to the heartbeat interval. "0" means "do not sample", which
// the config carries as a negative duration because zero is already
// "unset" there. An unparseable value is logged and ignored rather than
// killing a member over a telemetry knob (I-6).
func resourceSampleInterval(logger *slog.Logger, raw string) time.Duration {
	if raw == "" {
		return 0
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		logger.Warn("RESOURCE_SAMPLE_INTERVAL is not a duration, using the heartbeat interval", "value", raw, "error", err)
		return 0
	}

	if d <= 0 {
		return -1 // "do not sample"
	}

	return d
}

// feedIdleEvict resolves FEED_IDLE_EVICT into node.Config's FeedIdleEvict:
// how long a replica's Subscribe stream may ship nothing before the
// primary closes it (its board mark stays, so WAL retention holds; the
// follower re-subscribes once the primary is ahead again — see
// replication.ServerOptions.IdleEvict). Empty means unset — node.Config.
// withDefaults applies node.DefaultFeedIdleEvict. "off", "0", or any
// value that parses non-positive disables eviction outright (a stream
// then lives for the member's whole life), which the config carries as a
// negative duration because zero already means "unset" there.
//
// An unparseable value is WARNED about and the default used, exactly as
// RESOURCE_SAMPLE_INTERVAL and envInt64 do for every other tunable this
// file resolves: a member should come up serving traffic on a corrected
// number rather than refuse to start over a typo in a knob most
// operators will never touch.
func feedIdleEvict(logger *slog.Logger, raw string) time.Duration {
	switch raw {
	case "":
		return 0
	case "off":
		logger.Info("FEED_IDLE_EVICT disables idle eviction; a replica's Subscribe stream will never be closed for idleness")
		return -1
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		logger.Warn("FEED_IDLE_EVICT is not a duration; using the default",
			"value", raw, "default", node.DefaultFeedIdleEvict, "error", err)
		return 0
	}

	if d <= 0 {
		logger.Info("FEED_IDLE_EVICT disables idle eviction; a replica's Subscribe stream will never be closed for idleness",
			"value", raw)
		return -1
	}

	return d
}

// indexIdleClose resolves INDEX_IDLE_CLOSE into engine.Config's
// IndexIdleClose: how long a namespace's index store may go unused before
// the engine's janitor closes it (RFC-0018 §12). Empty means unset —
// engine.Config resolves zero to engine.DefaultIndexIdleClose lazily, the
// same "0 ⇒ default" contract FeedIdleEvict carries above. "off", "0", or
// any value that parses non-positive disables the janitor outright (an
// index store then stays open for the member's whole life, today's
// behaviour), carried as a negative duration since zero already means
// "unset" here. An unparseable value is WARNED about and the default
// used, the same rule feedIdleEvict follows. Every branch logs once,
// unlike feedIdleEvict, since nothing else echoes this knob's effective
// value at startup the way "request caps in force" does for the others.
func indexIdleClose(logger *slog.Logger, raw string) time.Duration {
	switch raw {
	case "":
		logger.Info("INDEX_IDLE_CLOSE unset; using the default", "ttl", engine.DefaultIndexIdleClose)
		return 0
	case "off":
		logger.Info("INDEX_IDLE_CLOSE disables the index janitor; a namespace's index store will never be closed for idleness")
		return -1
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		logger.Warn("INDEX_IDLE_CLOSE is not a duration; using the default",
			"value", raw, "default", engine.DefaultIndexIdleClose, "error", err)
		return 0
	}

	if d <= 0 {
		logger.Info("INDEX_IDLE_CLOSE disables the index janitor; a namespace's index store will never be closed for idleness",
			"value", raw)
		return -1
	}

	logger.Info("index idle close", "ttl", d)
	return d
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

// eventsTailCaps reads the live-tail count caps. The tenant default is
// three quarters of the member cap just read. An explicit
// MEMBER_EVENTS_MAX_PER_TENANT wins, including 0.
func eventsTailCaps(logger *slog.Logger) eventsCaps {
	events := defaultEventsCaps()
	events.MaxStreams = envInt(logger, "MEMBER_EVENTS_MAX_STREAMS", events.MaxStreams)
	events.MaxPerNamespace = envInt(logger, "MEMBER_EVENTS_MAX_PER_NAMESPACE", events.MaxPerNamespace)
	events.MaxPerIdentity = envInt(logger, "MEMBER_EVENTS_MAX_PER_IDENTITY", events.MaxPerIdentity)
	fallback := tenantCapDefault(events.MaxStreams)
	if os.Getenv("MEMBER_EVENTS_MAX_PER_TENANT") == "" {
		events.MaxPerTenant = fallback
	} else {
		events.MaxPerTenant = envInt(logger, "MEMBER_EVENTS_MAX_PER_TENANT", fallback)
	}

	return events
}

// tenantCapDefault is three quarters of the member cap. A member cap of
// 0 stays 0: the route is off, and a fraction of that cap is not a number
// of tails.
func tenantCapDefault(member int) int {
	if member <= 0 {
		return 0
	}

	return member - member/4
}

// envInt64 reads key as a NON-NEGATIVE base-10 int64 — the shape every
// request cap takes, where 0 means "disabled" and a negative is never
// meaningful. An unset var takes def silently; a var the operator DID set
// but that does not parse (a unit suffix such as "8Mi" is the likely
// mistake, since the chart's own values speak in those) or that is negative
// takes def and says so at Warn, the way RESOURCE_SAMPLE_INTERVAL already
// does. Silence there would leave a member running an untuned cap with
// nothing in the log to say the operator's number was thrown away — and a
// negative one is worse than untuned: a negative APPEND_MAX_BYTES would
// make http.MaxBytesReader refuse every append body outright.
func envInt64(logger *slog.Logger, key string, def int64) int64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}

	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		logger.Warn("env value is not a base-10 number of bytes/rows; using the default",
			"env", key, "value", raw, "default", def, "error", err)
		return def
	}

	if n < 0 {
		logger.Warn("env value is negative; using the default (0 is how a cap is disabled)",
			"env", key, "value", n, "default", def)
		return def
	}

	return n
}

// envInt is envInt64 for an int-valued cap.
func envInt(logger *slog.Logger, key string, def int) int {
	return int(envInt64(logger, key, int64(def)))
}

// applyGoMemLimit sets the Go runtime's soft memory limit (debug.
// SetMemoryLimit) to 80% of the container's cgroup memory limit, UNLESS
// the operator already set GOMEMLIMIT — Go honours that itself, and
// overriding it here would fight the operator's own choice. A host with
// no cgroup limit (bare metal, or a dev machine) leaves the runtime's
// default (effectively unlimited) untouched; this is a backstop under the
// block-load budget, not a substitute for it, so an untuned host is not a
// startup failure.
func applyGoMemLimit(logger *slog.Logger, cgroupLimitBytes int64, cgroupOK bool) {
	if v := os.Getenv("GOMEMLIMIT"); v != "" {
		logger.Info("GOMEMLIMIT set explicitly; the Go runtime honours it directly", "value", v)
		return
	}

	if !cgroupOK {
		logger.Info("GOMEMLIMIT not set and no cgroup memory limit found; leaving the Go runtime's own default")
		return
	}

	// A floor, because GOMEMLIMIT is a SOFT limit the collector chases: set
	// it low enough and the runtime spends its time collecting instead of
	// working, which is a worse failure than the one this backstops. 64 MiB
	// is far below any member's real limit (a typical member runs with 2 GiB) and only
	// ever trips on a rig whose cgroup limit is a toy.
	const goMemLimitFloor = 64 << 20

	soft := int64(float64(cgroupLimitBytes) * 0.8)
	if soft < goMemLimitFloor {
		logger.Warn("cgroup memory limit is too small to derive a useful GOMEMLIMIT; leaving the Go runtime's own default",
			"cgroup_limit_bytes", cgroupLimitBytes, "would_have_been", soft, "floor_bytes", goMemLimitFloor)
		return
	}

	debug.SetMemoryLimit(soft)
	logger.Info("GOMEMLIMIT defaulted from the cgroup memory limit",
		"cgroup_limit_bytes", cgroupLimitBytes, "gomemlimit_bytes", soft)
}

// blockLoadBudgetBytes resolves Config.BlockLoadBudgetBytes: the
// BLOCK_LOAD_BUDGET_BYTES env value when set (0 explicitly disables the
// budget — see the Config field's doc comment), otherwise 25% of the
// cgroup memory limit when known, or 512 MiB on a host with none (e.g.
// macOS dev).
func blockLoadBudgetBytes(logger *slog.Logger, cgroupLimitBytes int64, cgroupOK bool) int64 {
	const noCgroupDefault = 512 << 20

	fallback := int64(noCgroupDefault)
	if cgroupOK {
		fallback = int64(float64(cgroupLimitBytes) * 0.25)
	}

	if os.Getenv("BLOCK_LOAD_BUDGET_BYTES") == "" {
		logger.Info("block-load memory budget defaulted",
			"bytes", fallback, "from_cgroup_limit", cgroupOK)
		return fallback
	}

	// envInt64 already warns on a value the operator set that does not
	// parse or is negative, and answers fallback in either case.
	budget := envInt64(logger, "BLOCK_LOAD_BUDGET_BYTES", fallback)
	logger.Info("block-load memory budget set from the environment", "bytes", budget)

	return budget
}

// writeBudgetBytes resolves Config.WriteBudgetBytes (RFC-0022 D-M8): the
// WRITE_BUDGET_BYTES env value when set, otherwise ONE EIGHTH of the cgroup
// memory limit when known, or 256 MiB on a host with none.
//
// One eighth, not the block-load budget's quarter, because the two budgets
// buy very different amounts of heap per byte they admit. A block load's
// bytes ARE the heap it costs — a ratio of about 1. Unsealed bytes are not:
// measured (RFC-0022's 2026-09-19 amendment), a member's peak heap runs
// 2.3x–2.7x the unsealed bytes it is holding, because the rows sit in the
// memtable while a row group's column buffers are built beside them and the
// collector is allowed its own headroom on top. At a quarter of a 2 GiB
// member that is 512 MiB admitted for 1.29–1.37 GiB of heap, past the 1.6
// GiB GOMEMLIMIT before the block-load budget puts its own 512 MiB of block
// data beside it. At an eighth it is 256 MiB admitted for roughly 0.6–0.7
// GiB, which leaves room for the read side inside the same container.
// Chosen from those measurements rather than derived; an operator who
// measures their own shape tunes WRITE_BUDGET_BYTES.
//
// It diverges from blockLoadBudgetBytes on one more point: an operator-set
// 0 is NOT accepted as "disabled" (unlike BLOCK_LOAD_BUDGET_BYTES's 0,
// which is a legitimate "off"). Disabling the member-wide unsealed-bytes
// bound is exactly the defect (SR-25) this budget exists to close, so 0
// here is treated the way APPEND_MAX_BYTES=0 already is: a warning, and the
// computed default in its place.
//
// appendMaxBytes is the (already-resolved, never-zero) APPEND_MAX_BYTES —
// a single append can be up to that many bytes, so a write budget smaller
// than it could never admit even one append; that is a misconfiguration,
// not a valid "small budget", so it is CLAMPED up to appendMaxBytes (with a
// warning) rather than left to refuse every append forever.
func writeBudgetBytes(logger *slog.Logger, cgroupLimitBytes int64, cgroupOK bool, appendMaxBytes int64) int64 {
	const noCgroupDefault = 256 << 20

	fallback := int64(noCgroupDefault)
	if cgroupOK {
		fallback = cgroupLimitBytes / 8
	}

	budget := fallback
	switch raw := os.Getenv("WRITE_BUDGET_BYTES"); raw {
	case "":
		logger.Info("write memory budget defaulted", "bytes", fallback, "from_cgroup_limit", cgroupOK)
	case "0":
		logger.Warn("WRITE_BUDGET_BYTES=0 is not accepted (the write budget is always bounded); using the default",
			"default", fallback)
	default:
		// envInt64 already warns on a value that does not parse or is
		// negative, and answers fallback in either case; a value that
		// parses to a non-negative 0 by some other spelling (e.g. "00")
		// falls through to the APPEND_MAX_BYTES clamp below like any other
		// too-small budget.
		budget = envInt64(logger, "WRITE_BUDGET_BYTES", fallback)
		logger.Info("write memory budget set from the environment", "bytes", budget)
	}

	if budget < appendMaxBytes {
		logger.Warn("write budget is smaller than APPEND_MAX_BYTES; clamping up (a budget this small could never admit one append)",
			"write_budget_bytes", budget, "append_max_bytes", appendMaxBytes)
		budget = appendMaxBytes
	}

	return budget
}

// writeIdentityShareDefault is two segment maxima plus one append. A
// segment maximum of 0 uses the engine default. The result is clamped
// to the write budget.
func writeIdentityShareDefault(budget, segmentMax, appendMax int64) int64 {
	if segmentMax <= 0 {
		segmentMax = engine.DefaultConfig().SegmentMaxBytes
	}

	n := 2*segmentMax + appendMax
	if n < 1 {
		n = budget
	}

	if budget > 0 && n > budget {
		return budget
	}

	return n
}

// writeTenantShareBytes is half of the write budget when the env is unset.
func writeTenantShareBytes(logger *slog.Logger, engineConfig engine.Config) int64 {
	return shareBytes(logger, "WRITE_TENANT_SHARE_BYTES", engineConfig.WriteBudgetBytes, 2)
}

// shareBytes is limit/parts when the env is unset or 0. A positive value
// is the share. A share above the budget is clamped to the budget.
func shareBytes(logger *slog.Logger, key string, limit, parts int64) int64 {
	fallback := limit / parts
	if limit > 0 && fallback < 1 {
		fallback = 1
	}

	return shareBytesOr(logger, key, limit, fallback)
}

// shareBytesOr is fallback when the env is unset or 0. A positive value
// is the share. A share above the budget is clamped to the budget.
func shareBytesOr(logger *slog.Logger, key string, limit, fallback int64) int64 {
	if limit > 0 && fallback > limit {
		fallback = limit
	}

	if limit > 0 && fallback < 1 {
		fallback = 1
	}

	n := envInt64(logger, key, fallback)
	if n == 0 {
		if os.Getenv(key) == "0" {
			logger.Warn("budget share of 0 is not accepted; using the default", "env", key, "bytes", fallback)
		}

		return fallback
	}

	if limit > 0 && n > limit {
		logger.Warn("budget share is above the budget; clamping to the budget", "env", key, "set", n, "budget", limit)
		return limit
	}

	if os.Getenv(key) != "" {
		logger.Info("budget share set from the environment", "env", key, "bytes", n)
	}

	return n
}

// eventsBatchBytes is the tail batch cap. 0 is not accepted.
func eventsBatchBytes(logger *slog.Logger, def int64) int64 {
	n := envInt64(logger, "MEMBER_EVENTS_BATCH_BYTES", def)
	if n == 0 {
		if os.Getenv("MEMBER_EVENTS_BATCH_BYTES") == "0" {
			logger.Warn("MEMBER_EVENTS_BATCH_BYTES=0 is not accepted; using the default", "bytes", def)
		}

		return def
	}

	return n
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "member"
	}

	return h
}

func fail(logger *slog.Logger, what string, err error) {
	logger.Error(what, "error", err)
	os.Exit(1)
}

// admission bundles the member's limiters and the trust/exempt config the
// gate and the outer middleware both need.
type admission struct {
	read    *admit.Limiter // fair-share read ceiling, keyed by identity
	write   *admit.Limiter // fair-share write ceiling, keyed by identity
	ip      *admit.Limiter // coarse per-forwarded-IP flat cap for unauthenticated volume
	proxies *admit.TrustedProxies
	exempt  map[string]bool // identities never charged the per-identity ceiling
	counter *admissionCounter
}

// ipKey charges a request to its forwarded client IP, skipping the liveness
// and status probes and the CORS preflight so admission control never trips
// a health check.
func (a admission) ipKey(r *http.Request) string {
	switch {
	case r.Method == http.MethodOptions:
		return ""
	case r.URL.Path == "/health" || r.URL.Path == "/readyz" || r.URL.Path == "/status" || r.URL.Path == "/api/v1/version":
		return ""
	}

	return a.proxies.ForwardedIP(r)
}

// admissionCounter counts responses shed by the ceilings, for /status, so a
// real false positive is visible without a per-request log flood.
type admissionCounter struct{ n atomic.Int64 }

func (c *admissionCounter) inc()         { c.n.Add(1) }
func (c *admissionCounter) total() int64 { return c.n.Load() }

// identitySet turns a list of identity subjects into a lookup set.
func identitySet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			set[id] = true
		}
	}

	return set
}

// splitComma splits a comma-separated env value, trimming spaces and dropping
// empties.
func splitComma(v string) []string {
	if v == "" {
		return nil
	}

	parts := strings.Split(v, ",")
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}

	return out
}

// logAdmission announces which ceilings are armed.
func logAdmission(logger *slog.Logger, surface string, read, write, ip *admit.Limiter) {
	if read.Enabled() || write.Enabled() || ip.Enabled() {
		logger.Info(surface+" admission control armed",
			"read_ceiling_on", read.Enabled(), "write_ceiling_on", write.Enabled(), "per_ip_on", ip.Enabled())
	}
}

const (
	// Generous default ceilings: admission control ships ON,
	// sized so an honest fleet never sees a 429; the operator
	// tightens them once real traffic is measured. 0 in the env disables a
	// ceiling.
	defaultReadCeiling  = 20000 // member read requests/s, shared fair across identities
	defaultWriteCeiling = 10000 // member write requests/s, shared fair across identities
)

// startAdmissionSweeps runs each enabled limiter's idle-bucket sweep on a
// timer, so a wave of one-shot callers does not leave their buckets around.
func startAdmissionSweeps(ctx context.Context, limiters ...*admit.Limiter) {
	for _, l := range limiters {
		if !l.Enabled() {
			continue
		}

		go func(l *admit.Limiter) {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					l.Sweep()
				}
			}
		}(l)
	}
}

// envFloat reads key as a non-negative float (requests per second). Empty,
// zero or an unparseable value leaves the limiter disabled, so admission
// control is opt-in and a typo never turns it on with a surprising rate.
func envFloat(logger *slog.Logger, key string, def float64) float64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}

	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		logger.Warn("env value is not a number (requests/second); using the default",
			"env", key, "value", raw, "default", def, "error", err)
		return def
	}

	if f < 0 {
		logger.Warn("env value is negative; using the default (0 disables the limiter)",
			"env", key, "value", f, "default", def)
		return def
	}

	return f
}
