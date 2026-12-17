// Command statefs-node-cluster is the directory: the control plane of a
// statefs cluster. Member groups self-register and heartbeat; the directory
// places each new namespace on a group, answers which group owns a
// namespace (resolve, route), keeps the roster and the term ledger,
// promotes a new primary when one fails, and holds identity: tenants, keys,
// the token exchange and the tickets members verify.
//
// No row passes through it. A client resolves a namespace once, then talks
// to the owning group's primary directly; the old /api/v1/state proxy is
// gone. See README.md for the configuration and the routes.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/config"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/queryroute"
	"github.com/quantumwake/statefs/cluster/pkg/telemetry"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/admit"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/resources"
)

// directoryResourceSampleInterval is the directory's own resource sample
// cadence (RFC-0020 D-R5) — the telemetry sampler's own tick, so the
// directory's numbers age at the same rate as the members' it serves.
const directoryResourceSampleInterval = 2 * time.Second

func main() {
	if len(os.Args) > 1 && os.Args[1] == checkTokenCommand {
		os.Exit(runCheckToken(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

	cfg := config.Load()
	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	// The id_token trust file is read before anything else touches the
	// store, so a bad file stops startup with or without Postgres.
	oidc := loadOIDC(cfg, logger)

	// Fail closed: refuse to run the control plane wide-open unless dev mode is
	// explicitly set.
	if cfg.RegisterToken == "" && !cfg.DevMode {
		logger.Error("refusing to start without CLUSTER_REGISTER_TOKEN (set CLUSTER_DEV_MODE=true to allow an open control plane)")
		os.Exit(1)
	}
	if cfg.RegisterToken == "" {
		logger.Warn("running with an OPEN control plane (CLUSTER_DEV_MODE) — register/heartbeat/telemetry require no token")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir, reg, inst, ready, closer, err := openStore(ctx, cfg, logger)
	if err != nil {
		logger.Error("store init failed", "error", err)
		os.Exit(1)
	}
	if closer != nil {
		defer closer()
	}

	// Placement strategy for brand-new namespaces (runs once, at birth).
	placement := cluster.NewConsistentHash(cfg.PlacementReplicas)

	// The router: resolves a namespace to its owning node group.
	router := cluster.NewRouter(dir, reg, placement, logger)
	if left, ok := any(dir).(cluster.LeftoverSource); ok {
		router.WithLeftovers(left)
	}

	// The directory's HTTP surface.
	srv := api.New(router, reg, dir, cfg.RegisterToken, logger)

	// RFC-0020 D-R5: the directory reports its own resources the same way
	// a member does, from a collector over its own working directory with
	// no engine hook (the directory has no engine). The cadence matches
	// the telemetry sampler's tick, so the directory's own numbers are as
	// fresh as the members' ones it serves beside them.
	workingDirectory, err := os.Getwd()
	if err != nil {
		workingDirectory = "."
	}

	resourceCollector := resources.New(workingDirectory, nil)
	go resourceCollector.Run(ctx, directoryResourceSampleInterval)
	srv.WithResources(resourceCollector)

	if inst != nil {
		srv.WithInstances(inst)
		srv.WithScopes(inst)
		srv.WithPendingDeletes(inst)
		// Namespace transfer (RFC-0036): the worker below drives each one.
		srv.WithTransfers(inst)
		// The namespace trash (soft delete with a per-tenant retention
		// window): DELETE moves a namespace to the trash, trashPurgeLoop
		// purges it once its window has passed.
		srv.WithTrash(inst)
		logger.Info("replication groups enabled (postgres instance store)")

		// Chart history: sample member health into the in-memory telemetry
		// adapter (P13 — richer sinks plug in behind the same port; never
		// the cluster this directory manages).
		sink := telemetry.NewMemorySink(0)
		sampler := &telemetry.Sampler{Roster: reg, Members: inst, Sink: sink, Log: logger}
		go sampler.Run(ctx)
		srv.WithTelemetryHistory(sink)
	}

	// Authnz (P12): static + JWT providers -> login-minted Bearer claims
	// -> scope intersection on every listing/search. Disabled without a
	// secret (open dev deployments unchanged).
	if cfg.AuthJWTSecret != "" {
		var users []auth.StaticUser
		if cfg.AuthUsersJSON != "" {
			if err := json.Unmarshal([]byte(cfg.AuthUsersJSON), &users); err != nil {
				logger.Error("AUTH_USERS parse failed", "error", err)
				os.Exit(1)
			}
		}

		// RFC-0011 v2: ordinary requests carry ONLY short-lived acting
		// tokens (JWT) — authenticators (passwords, api keys, keypairs)
		// are presented solely at the /auth/token exchange. The env
		// break-glass users remain for an operator locked out of the
		// store.
		minter := auth.NewJWT([]byte(cfg.AuthJWTSecret), nil)
		chain := auth.Chain{auth.NewStatic(users), minter}
		srv.WithAuth(chain, minter, 0)
		srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
		logger.Info("authnz enabled", "static_users", len(users))

		// Identity surface + data-plane ticket minting (RFC-0011). The
		// signing key lives SEALED in the store, provisioned on first
		// boot; the deployment carries one secret (the service KEK).
		// Without the KEK the identity surface still runs (tenants,
		// users, keys) but no tickets mint — members stay open.
		if inst != nil {
			var signer vault.KeySigner
			if cfg.VaultSecret != "" {
				sealer, err := vault.NewSecretSealer(cfg.VaultSecret)
				if err != nil {
					logger.Error("vault sealer init failed", "error", err)
					os.Exit(1)
				}

				signer, err = vault.OpenOrCreateSigner(ctx, inst, sealer, vault.TicketKeyName)
				if err != nil {
					logger.Error("vault signing key init failed", "error", err)
					os.Exit(1)
				}

				logger.Info("data-plane ticket minting enabled (vault-backed signing key)")
			} else {
				logger.Warn("CLUSTER_VAULT_SECRET not set — identity enabled WITHOUT ticket minting (data plane stays open)")
			}

			srv.WithIdentity(inst, signer, 0)
			wireOIDC(srv, oidc, logger)
		} else if oidc != nil {
			// loadOIDC already refused an empty DSN; this is the store
			// opening without the identity surface all the same.
			logger.Error("AUTH_OIDC_CONFIG set but the identity store is unavailable; refusing to start without the configured issuers")
			os.Exit(1)
		}

		// Tenant query routing (RFC-0008): the directory routes
		// /api/v1/query to the caller's per-tenant query service. Static
		// deployer = the Helm-provisioned services (URL pattern); a
		// Kubernetes deployer (on-demand) plugs in via the same interface.
		if pattern := os.Getenv("QUERY_URL_PATTERN"); pattern != "" {
			resolver := &queryroute.Resolver{Deployer: queryroute.Static{Pattern: pattern}}
			// RFC-0011 §2: the claim key is "tenant" (identity-backed
			// principals always carry it; TENANT_CLAIM remains the
			// override for legacy static users).
			tenantClaim := os.Getenv("TENANT_CLAIM")
			if tenantClaim == "" {
				tenantClaim = "tenant"
			}

			srv.WithQueryResolver(resolver, tenantClaim)
			logger.Info("tenant query resolver enabled", "pattern", pattern)
		}
	}
	srv.MaxBodyBytes = cfg.MaxBodyBytes
	srv.PublicURL = os.Getenv("PUBLIC_URL") // names this installation in enrollment URLs
	srv.Read = clustercred.NewStatic(cfg.ReadToken)
	srv.Service = clustercred.NewStatic(cfg.ServiceToken)
	srv.MinClientVersions = api.ParseMinClientVersions(cfg.MinClientVersions, logger)
	srv.AllowPrivateNodes = cfg.AllowPrivateNodes
	srv.CORSOrigins = cfg.CORSOrigins
	srv.MaxNamespaceLen = cfg.MaxNamespaceLen
	srv.Readiness = ready
	srv.AccessLog = cfg.AccessLog

	// Per-caller admission control: one caller must not
	// saturate the directory, and the pre-auth routes must not be a free
	// brute-force oracle (SR-28/SR-34). DIRECTORY_RATE_PER_IP requests/s per
	// forwarded client IP, OFF unless set; over it, 429 + Retry-After.
	if rate := envFloat(logger, "DIRECTORY_RATE_PER_IP", 0); rate > 0 {
		srv.RateLimiter = admit.New(admit.Config{Rate: rate, Burst: envFloat(logger, "DIRECTORY_RATE_BURST_PER_IP", 0)})
		if proxies, perr := admit.ParseTrustedProxies(splitComma(os.Getenv("DIRECTORY_TRUSTED_PROXIES"))); perr != nil {
			logger.Warn("some DIRECTORY_TRUSTED_PROXIES were unparseable and skipped", "error", perr)
			srv.TrustedProxies = proxies
		} else {
			srv.TrustedProxies = proxies
		}
		startAdmissionSweep(srv.RateLimiter)
		logger.Info("directory admission control armed", "per_ip_rate", rate)
	}
	srv.ConsoleToken = cfg.ConsoleToken
	// RFC-0023: namespace move is disabled —
	// not open — until an operator configures a console credential. Warn
	// once at startup rather than only on the first refused call, so the
	// gap is visible to whoever reads the boot log.
	if len(cfg.ConsoleToken) < api.MinConsoleTokenLen {
		logger.Warn("CONSOLE_TOKEN not set (or shorter than 32 characters) — namespace move (RFC-0023) is DISABLED, not open")
	}

	// The console's "open the cluster" view: configuration + store shape.
	backend := "in-memory"
	if inst != nil {
		backend = "postgres"
		srv.DescribeStore = func(ctx context.Context) (any, error) { return inst.Describe(ctx) }
	}

	srv.Info = map[string]any{
		"backend":              backend,
		"dev_mode":             cfg.DevMode,
		"allow_private_nodes":  cfg.AllowPrivateNodes,
		"sweep_interval":       cfg.SweepInterval.String(),
		"node_ttl":             cfg.NodeTTL.String(),
		"instance_suspect_ttl": cfg.InstanceSuspectTTL.String(),
		"instance_dead_ttl":    cfg.InstanceDeadTTL.String(),
		"placement_replicas":   cfg.PlacementReplicas,
		"max_namespace_len":    cfg.MaxNamespaceLen,
	}

	// Sweeper election (multi-directory coordination): any number of
	// directory instances may serve the API against the same Postgres, but
	// only the advisory-lock holder runs the background sweeps. In-memory
	// mode has no peers, so it always sweeps.
	lead := alwaysLead()
	if inst != nil {
		sl := inst.SweepLead()
		defer sl.Release()
		lead = sl.TryAcquire
	}

	go reapLoop(ctx, reg, dir, srv, cfg, logger, lead)
	if inst != nil {
		go instanceReapLoop(ctx, inst, srv, cfg, logger, lead)
		go identityRetireLoop(ctx, inst, cfg, logger, lead)
		go trashPurgeLoop(ctx, srv, cfg, logger, lead)
		go srv.NewTransferWorker().Run(ctx, cfg.SweepInterval, lead, func(msg string, err error) { logger.Warn(msg, "error", err) })
	}

	httpSrv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
	go func() {
		logger.Info("cluster listening", "port", cfg.Port,
			"register_token_set", cfg.RegisterToken != "", "read_token_set", cfg.ReadToken != "",
			"allow_private_nodes", cfg.AllowPrivateNodes)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server error", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

// openStore selects the Postgres directory when DSN is set, else in-memory. The
// returned `ready` is a readiness probe (nil for in-memory = always ready).
func openStore(ctx context.Context, cfg config.Config, logger *slog.Logger) (cluster.Directory, cluster.NodeRegistry, *postgres.Store, func(context.Context) error, func() error, error) {
	if cfg.DSN == "" {
		logger.Info("using in-memory directory (no DSN; replication groups disabled)")
		return inmem.NewDirectory(), inmem.NewRegistry(), nil, nil, nil, nil
	}
	store, err := postgres.New(ctx, cfg.DSN, postgres.Options{
		MaxOpenConns:  cfg.DBMaxOpenConns,
		MaxIdleConns:  cfg.DBMaxIdleConns,
		ConnMaxLife:   cfg.DBConnMaxLife,
		StatsCacheTTL: cfg.StatsCacheTTL,
	})
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if err := store.Migrate(ctx); err != nil {
		_ = store.Close()
		return nil, nil, nil, nil, nil, err
	}
	logger.Info("using postgres directory")
	return store, store, store, store.Ping, store.Close, nil
}

// leadFunc answers "may this instance sweep right now?" — backed by the
// Postgres advisory lock in multi-directory deployments.
type leadFunc func(context.Context) (bool, error)

// alwaysLead is the single-instance (in-memory) fallback.
func alwaysLead() leadFunc {
	return func(context.Context) (bool, error) { return true, nil }
}

// identityRetireLoop retires ephemeral identities whose idle window has
// passed (invitation enrollment, handoff §3): their authenticators go, so
// no further exchange succeeds; their seats are stamped retired_at and
// KEPT, so ownership, grants and audit still resolve to a name. Nothing
// they own is deleted — the sponsor reaches it, and so does an admin.
// The same tick also sweeps expired assertion-replay nonces (RFC-0019
// §6.2, D-A4) — housekeeping only, next to the identity sweep because
// both trim rows whose only purpose was a now-past time window.
func identityRetireLoop(ctx context.Context, store *postgres.Store, cfg config.Config, logger *slog.Logger, lead leadFunc) {
	t := time.NewTicker(cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ok, err := lead(ctx); err != nil || !ok {
				continue // standby: another directory holds the sweeper lock
			}

			n, err := store.RetireExpiredIdentities(ctx)
			if err != nil {
				logger.Warn("identity retirement failed", "error", err)
			} else if n > 0 {
				logger.Info("retired ephemeral identities (keys deleted, seats kept)", "count", n)
			}

			if swept, err := store.SweepAssertionNonces(ctx, time.Now()); err != nil {
				logger.Warn("assertion nonce sweep failed", "error", err)
			} else if swept > 0 {
				logger.Info("swept expired assertion nonces", "count", swept)
			}

			if swept, err := store.SweepTokenIssues(ctx, time.Now()); err != nil {
				logger.Warn("token issue sweep failed", "error", err)
			} else if swept > 0 {
				logger.Info("swept token issue rows past retention", "count", swept, "retention", postgres.TokenIssueRetention.String())
			}
		}
	}
}

// trashPurgeLoop purges namespaces whose trash retention window has
// passed (api.Server.PurgeDueNamespaces: the ordinary teardown, claimed
// under a lease per namespace). Only the sweeper-lock holder runs it, the
// same gate as every other sweep, so several directory replicas never
// purge twice; the per-namespace lease covers an admin's purge now running
// on another replica at the same moment.
func trashPurgeLoop(ctx context.Context, srv *api.Server, cfg config.Config, logger *slog.Logger, lead leadFunc) {
	t := time.NewTicker(cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ok, err := lead(ctx); err != nil || !ok {
				continue // standby: another directory holds the sweeper lock
			}

			purged, err := srv.PurgeDueNamespaces(ctx)
			if err != nil {
				logger.Warn("trash purge sweep failed", "error", err)
				continue
			}

			if purged > 0 {
				logger.Info("trash purge sweep", "purged", purged)
			}
		}
	}
}

// instanceReapLoop advances instance liveness (ACTIVE→SUSPECT→DEAD) and lets
// the PG-arbiter promote for any group whose primary died — surfacing every
// promotion as a rotation event for the console.
//
// blockedLast is this loop's own memory of which groups D4-13's promotion
// floor blocked as of the PREVIOUS sweep, and WHY — so a group stuck
// leaderless for hours logs ONE line when it becomes blocked (and one more
// if the CAUSE changes: a different best candidate, or a different
// namespace — never merely because the blocked candidate's row count
// moved, which it does on every heartbeat while it catches up; see
// cluster.PromotionBlock.SameCause). It resets if sweeper leadership moves
// to another directory replica (each replica has its own memory, and only
// the lock holder sweeps) — a re-logged line on takeover is the accepted,
// harmless imprecision (same trade-off the resourceEvents tracker in
// cluster/pkg/api documents for its own rate-limit clock).
func instanceReapLoop(ctx context.Context, store *postgres.Store, srv *api.Server, cfg config.Config, logger *slog.Logger, lead leadFunc) {
	t := time.NewTicker(cfg.SweepInterval)
	defer t.Stop()
	blockedLast := map[string]cluster.PromotionBlock{}
	graceOpen := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ok, err := lead(ctx); err != nil || !ok {
				continue // standby: another directory holds the sweeper lock
			}

			promoted, blocked, err := store.ReapInstances(ctx, cfg.InstanceSuspectTTL, cfg.InstanceDeadTTL)
			if err != nil {
				logger.Warn("instance reap failed", "error", err)
				continue
			}

			// STAB-REP-6: one line when a grace window opens (the referee
			// was away longer than the suspect TTL and is holding its
			// judgement), and one when it closes — never one per sweep.
			if until, open, err := store.SweepGrace(ctx); err == nil && open != graceOpen {
				graceOpen = open
				if open {
					logger.Warn("instance reap: directory was away; holding liveness judgement", "until", until.UTC().Format(time.RFC3339))
				} else {
					logger.Info("instance reap: grace window closed; judging liveness again")
				}
			}
			for nodeID, term := range promoted {
				logger.Warn("failover promotion", "node_id", nodeID, "term", term)
				srv.RecordEvent("warn", nodeID, "promote",
					"failover: new primary at term "+strconv.FormatInt(term, 10))
			}

			// D4-13: one line per group per STATE CHANGE — newly blocked, or
			// blocked for a different CAUSE (another best candidate, another
			// namespace) — never one per sweep while stuck, and never one
			// per catch-up heartbeat.
			for nodeID, b := range blocked {
				if prev, ok := blockedLast[nodeID]; ok && prev.SameCause(b) {
					continue
				}

				logger.Warn("promotion blocked: floor not met", "node_id", nodeID,
					"best_candidate", b.BestCandidate, "namespace", b.Namespace,
					"primary_written", b.PrimaryWritten, "candidate_written", b.CandidateWritten)
				srv.RecordEvent("warn", nodeID, "promotion_blocked",
					"promotion blocked: "+b.BestCandidate+" is short on "+b.Namespace+" (primary="+
						strconv.FormatInt(b.PrimaryWritten, 10)+", candidate="+strconv.FormatInt(b.CandidateWritten, 10)+
						") — group left leaderless; retried every sweep, or override with a manual promote")
			}

			// A group that WAS blocked and no longer is, without appearing
			// in promoted this sweep, healed some other way (e.g. the old
			// primary rejoined) — worth one line, not silence.
			for nodeID := range blockedLast {
				if _, stillBlocked := blocked[nodeID]; stillBlocked {
					continue
				}

				if _, gotPromoted := promoted[nodeID]; gotPromoted {
					continue // already logged above
				}

				logger.Info("promotion floor cleared", "node_id", nodeID)
			}

			blockedLast = blocked

			// Retention backstop: long-DEAD members leave the roster, so
			// group leaders stop holding WAL for them. Generous TTL —
			// dying is not leaving; only the long-gone get purged.
			purged, err := store.PurgeInstances(ctx, cfg.InstancePurgeTTL)
			if err != nil {
				logger.Warn("instance purge failed", "error", err)
				continue
			}
			for _, id := range purged {
				logger.Warn("purged long-dead instance from roster (WAL retention released)", "instance", id)
				srv.RecordEvent("warn", id, "purge",
					"long-dead member removed from roster; leader releases its WAL retention")
			}
		}
	}
}

// reapLoop periodically marks stale nodes DOWN and surfaces each reap (with its
// blast radius) to the event feed so the console can show outages.
func reapLoop(ctx context.Context, reg cluster.NodeRegistry, dir cluster.Directory, srv *api.Server, cfg config.Config, logger *slog.Logger, lead leadFunc) {
	t := time.NewTicker(cfg.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ok, err := lead(ctx); err != nil || !ok {
				continue // standby: another directory holds the sweeper lock
			}

			reaped, err := reg.Reap(ctx, cfg.NodeTTL)
			if err != nil {
				logger.Warn("reap failed", "error", err)
				srv.RecordEvent("error", "", "reap", "reaper failed (store unreachable?): "+err.Error())
				continue
			}
			if len(reaped) == 0 {
				continue
			}
			byNode, _ := dir.CountPinsByNode(ctx) // blast radius per reaped node
			ids := make([]string, len(reaped))
			for i, n := range reaped {
				ids[i] = n.ID
				srv.RecordEvent("error", n.ID, "reap",
					"node marked DOWN; "+itoa(byNode[n.ID])+" pinned states now unavailable")
			}
			logger.Warn("reaped stale nodes", "count", len(reaped), "nodes", strings.Join(ids, ","))
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToUpper(level) {
	case "DEBUG":
		lvl = slog.LevelDebug
	case "WARN":
		lvl = slog.LevelWarn
	case "ERROR":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

// envFloat reads key as a non-negative float (requests per second); empty,
// zero or an unparseable value leaves the limiter off, so admission control
// is opt-in.
func envFloat(logger *slog.Logger, key string, def float64) float64 {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}

	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		logger.Warn("env value is not a number (requests/second); using the default", "env", key, "value", raw, "default", def, "error", err)
		return def
	}

	if f < 0 {
		logger.Warn("env value is negative; using the default (0 disables the limiter)", "env", key, "value", f, "default", def)
		return def
	}

	return f
}

// startAdmissionSweep drops idle buckets on a timer for the lifetime of the
// process (the directory runs until SIGTERM; the goroutine ending on exit is
// fine).
func startAdmissionSweep(l *admit.Limiter) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			l.Sweep()
		}
	}()
}

// splitComma splits a comma-separated env value, trimming and dropping empties.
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

// loadOIDC reads AUTH_OIDC_CONFIG. Anything wrong with the file (it
// cannot be read, an unknown field, trailing data, null, no issuer, an
// invalid rule) is fatal, and so is a valid file the directory could not
// act on (no DSN for the identity store, no AUTH_JWT_SECRET to mint
// acting tokens): starting without the issuers an operator configured
// would turn every federated login into a 401 with nothing said at boot
// but a warning. A change to the file needs a restart.
func loadOIDC(cfg config.Config, logger *slog.Logger) *auth.OIDC {
	if cfg.AuthOIDCConfig == "" {
		return nil
	}

	verifier, err := auth.NewOIDCFromFile(cfg.AuthOIDCConfig, auth.WithOIDCLogger(logger))
	if err != nil {
		logger.Error("AUTH_OIDC_CONFIG invalid", "path", cfg.AuthOIDCConfig, "error", err)
		os.Exit(1)
	}

	if cfg.AuthJWTSecret == "" {
		logger.Error("AUTH_OIDC_CONFIG set without AUTH_JWT_SECRET: the id_token exchange mints acting tokens with it")
		os.Exit(1)
	}

	if cfg.DSN == "" {
		logger.Error("AUTH_OIDC_CONFIG set without DSN: the id_token exchange needs the identity store")
		os.Exit(1)
	}

	return verifier
}

// wireOIDC trusts the issuers loadOIDC read (nil: none).
func wireOIDC(srv *api.Server, verifier *auth.OIDC, logger *slog.Logger) {
	if verifier == nil {
		return
	}

	srv.WithOIDC(verifier)
	for _, iss := range verifier.Issuers() {
		logger.Info("id_token issuer trusted", "issuer", iss.Issuer, "audiences", strings.Join(iss.RegisteredAudiences(), ","),
			"tenants", strings.Join(iss.Tenants, ","), "allow_insecure_http", iss.AllowInsecureHTTP)
	}
}
