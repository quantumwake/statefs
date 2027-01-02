// Package api is the directory's HTTP surface: the control endpoints
// members use to register and heartbeat, the resolve/route lookups writers
// and readers use to find the owning node, and the operator/console
// endpoints (groups, promote, events, metrics, admin verbs). Pure stdlib
// net/http. The directory is NEVER a data hop: data flows client<->node
// and node<->node; this API only answers WHERE, it never carries WHAT.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"encoding/base64"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/admit"
	"github.com/quantumwake/statefs/pkg/buildinfo"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/resources"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// base64std renders key material for JSON transport.
func base64std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// Server wires the cluster HTTP handlers over the domain Router and ports.
type Server struct {
	router    *cluster.Router
	reg       cluster.NodeRegistry
	dir       cluster.Directory
	cluster   clustercred.Credential   // the cluster-plane credential (open when nothing configured)
	instances InstanceStore            // nil = replication groups disabled (see groups.go)
	scopes    ScopeStore               // nil = namespace identity disabled (see namespaces.go)
	scopeAuth ScopeAuthorizer          // nil = token gates alone; P12 claims-scoping seam
	authn     auth.CredentialValidator // nil = auth disabled (no /auth/login, no Bearer)
	minter    *auth.JWT                // login's token issuer
	tokenTTL  time.Duration
	identity  IdentityStore      // nil = identity surface disabled (RFC-0011)
	oidc      *auth.OIDC         // nil = no trusted id_token issuer (/auth/token refuses id_token)
	accounts  AccountStore       // nil = no account routes (RFC-0031; accounts.go)
	sponsors  SponsorStore       // nil = no sponsored agents (RFC-0031 phase 2; sponsors.go)
	pending   PendingDeleteStore // nil = pending deletes off (RFC-0029; also needs ticketSigner)
	transfers TransferStore      // nil = no namespace transfers (RFC-0036; transfer.go)

	// transferMembers is the port for the transfer's calls to members;
	// transferMargin is the wait after the last old write ticket (§4.1).
	transferMembers cluster.TransferMembers
	transferMargin  time.Duration
	trash           TrashStore // nil = no trash: DELETE tears a namespace down at once (trash.go)

	// checkPassphrase is the KDF behind a seam (nil = auth.CheckPassphrase).
	checkPassphrase func(stored, presented string) bool
	// checkPassword is bcrypt behind a seam (nil = auth.CheckPassword).
	checkPassword func(hash, password string) bool
	ticketSigner  vault.KeySigner // nil = ticket minting disabled
	// ticketVerify is the directory's own verifier over its verify key, for
	// the routes a grant ticket may authorize (handleRoute); built once.
	ticketVerifyOnce sync.Once
	ticketVerify     *ticket.Verifier
	ticketVerifyErr  error
	ticketTTL        time.Duration
	queryResolve     http.Handler // nil = tenant query routing disabled
	log              *slog.Logger

	// MaxBodyBytes caps control-endpoint request bodies (register/heartbeat) to
	// avoid unbounded reads. Zero falls back to defaultMaxBodyBytes.
	MaxBodyBytes int64

	// RateLimiter, when set, admits at most a rate of requests per forwarded
	// client IP across the whole surface, answering 429 + Retry-After over it.
	// It is the directory's volumetric guard, and it
	// throttles the pre-auth brute-force routes (/auth/login, /auth/token,
	// /auth/oidc/code, /auth/enroll) a WAF would otherwise be the only defence for. nil = off.
	RateLimiter *admit.Limiter

	// TrustedProxies decides whether a request's X-Forwarded-For may be
	// believed by RateLimiter (empty = trust nothing, key by the socket).
	TrustedProxies *admit.TrustedProxies

	// PublicURL is this installation's directory as clients reach it
	// (https://directory.example.com). It names the installation inside
	// enrollment URLs; empty → derived from the request's forwarded host.
	PublicURL string

	// Read, when enabled, gates the read endpoints (nodes/stats/metrics/
	// events/route). Open = the default; reads are in-cluster only.
	Read clustercred.Credential

	// Service is the LIMITED service-to-service credential: it passes the
	// read gate and /auth/introspect, never the operator plane. The
	// secret-less query service holds THIS — a pod that only needs "who is
	// this bearer" and reads must not carry a token that can evict nodes.
	Service clustercred.Credential
	// AllowPrivateNodes permits node base_url hosts that resolve to loopback/
	// link-local/private ranges. Off by default (SSRF guard); on for a trusted
	// private network (compose/dev).
	AllowPrivateNodes bool
	// CORSOrigins is the browser-origin allowlist. Empty = no CORS headers;
	// a single "*" reflects any origin (dev only). RFC-0019 §15.5 (D-A9,
	// amended 2026-09-13): this is also folded into every member's CORS
	// union on the settings pull (handleGroupSettings) as the OPERATOR'S
	// own contribution — every application seat adds its own list beside
	// it (Store.ApplicationOrigins); this field alone is the fallback
	// when the identity subsystem is off.
	CORSOrigins []string
	// MaxNamespaceLen rejects oversized namespaces (0 → no cap).
	MaxNamespaceLen int

	// ChosenIDs is the rule on a namespace id a CLIENT supplies:
	// the zero value, ChosenIDsMinted,
	// is what the binary runs — a bearer or an application gets the
	// server's UUID, or must supply one that is a UUID or as random. The
	// operator keeps naming rights either way. ChosenIDsAny exists for
	// the test rigs written before the rule, which name namespaces by
	// hand; the binary never sets it.
	ChosenIDs ChosenIDPolicy

	// Readiness, if set, is called by /readyz to check backing-store health.
	// nil → always ready (in-memory store).
	Readiness func(ctx context.Context) error

	// AccessLog emits one structured log line per request (method/path/status/latency).
	AccessLog bool

	// Info is the deployment's configuration summary, shown by the console
	// when the cluster node is opened (set by the service main; nil = {}).
	Info map[string]any

	// DescribeStore, when set, reports the backing store's structure
	// (backend name + tables) for the console's database view.
	DescribeStore func(ctx context.Context) (any, error)

	metrics *Metrics
	events  *Events
	nodeTel *NodeTelemetry

	// resourceEvents turns a rise in a member's memory_oom_kills /
	// memory_limit_hits (RFC-0020 amendment §14) into an events entry --
	// checked on every instance heartbeat (handleInstanceHeartbeat).
	resourceEvents *resourceEventTracker

	// telHistory serves the console's chart history (nil ⇒ 404).
	telHistory TelemetryHistory

	// resources is the directory's OWN resource sample (RFC-0020 §6.3,
	// D-R5) — a collector built with the directory's working directory
	// and a nil engine hook. nil ⇒ GET .../cluster/metrics carries no
	// "directory" key, same as before this RFC.
	resources resources.Collector

	// MinClientVersions is the per-client version floor GET
	// /api/v1/version serves under "min_clients" — set once at startup
	// from MIN_CLIENT_VERSIONS via ParseMinClientVersions. Handler
	// marshals it into the response body once, so it must be set BEFORE
	// Handler is called; a later write is not picked up (and would be a
	// data race against the request goroutines). nil is no floors
	// configured, served as {} and never as JSON null.
	MinClientVersions map[string]string

	// ConsoleToken gates the three RFC-0023 namespace-move routes to the
	// operator console ALONE (only the operator
	// console, whose sign-in is the most privileged credential on the
	// cluster, may move namespaces). See authorizeConsole's doc comment
	// for the full rationale and the fail-closed rule: unlike every other
	// credential on this struct, an EMPTY or short ConsoleToken does not
	// mean "open" — it means these three routes are disabled (503).
	ConsoleToken string
}

const defaultMaxBodyBytes = 1 << 20 // 1 MiB

func (s *Server) bodyLimit() int64 {
	if s.MaxBodyBytes > 0 {
		return s.MaxBodyBytes
	}
	return defaultMaxBodyBytes
}

// New constructs a Server.
//
//	router        namespace -> owning-group resolution (placement + pins);
//	              the routing half every request path goes through.
//	reg           node membership and liveness registry (register,
//	              heartbeat, reap, cordon).
//	dir           the namespace -> node pin store (birth certificates).
//	registerToken control-plane auth: if non-empty, register/heartbeat/
//	              telemetry require it as X-Cluster-Token. Empty = open
//	              (dev mode).
//	logger        may be nil (falls back to slog.Default).
//
// Optional behavior (read tokens, CORS, body caps, SSRF allowances,
// readiness) is configured via the exported Server fields after New;
// replication-group endpoints switch on via WithInstances.
func New(
	router *cluster.Router,
	reg cluster.NodeRegistry,
	dir cluster.Directory,
	// --
	registerToken string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{router: router, reg: reg, dir: dir, cluster: clustercred.NewStatic(registerToken),
		Read: clustercred.NewStatic(""), Service: clustercred.NewStatic(""),
		log: logger, metrics: NewMetrics(time.Now()), events: NewEvents(eventsCapacity), nodeTel: NewNodeTelemetry(),
		resourceEvents: newResourceEventTracker()}
}

// SetLogger is the logger the directory writes, including each change line.
func (s *Server) SetLogger(log *slog.Logger) {
	if log != nil {
		s.log = log
	}
}

// Handler builds the route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	// GET /api/v1/version — the third route with no credential check, and
	// the whole list is §2a of docs/cluster/PERMISSIONS.md. Unauthenticated
	// by construction (no authorizeRead call), same as /health above: a
	// client must be able to learn its own version floor before it holds
	// any credential. It discloses the release tag and the configured
	// floors, nothing else. The body never changes after startup, so it is
	// marshalled HERE, once, and served as bytes — an open route must not
	// allocate or re-marshal per request (security framework SC-34). Go's
	// mux matches HEAD on a "GET" pattern, so HEAD answers these same
	// headers with no body.
	versionBody := buildVersionBody(buildinfo.Version, buildinfo.Statefs(), s.MinClientVersions)
	mux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		serveVersion(w, versionBody)
	})

	mux.HandleFunc("POST /api/v1/cluster/register", s.handleRegister)
	mux.HandleFunc("POST /api/v1/cluster/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("POST /api/v1/cluster/telemetry", s.handleTelemetry)
	mux.HandleFunc("GET /api/v1/cluster/info", s.handleInfo)
	mux.HandleFunc("GET /api/v1/cluster/nodes", s.handleNodes)
	mux.HandleFunc("GET /api/v1/cluster/stats", s.handleStats)
	mux.HandleFunc("GET /api/v1/cluster/metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/v1/cluster/telemetry/history", s.handleTelemetryHistory)
	mux.HandleFunc("GET /api/v1/cluster/events", s.handleEvents)
	mux.HandleFunc("GET /api/v1/cluster/route/{id}", s.handleRoute)
	mux.HandleFunc("POST /auth/login", s.handleLogin)
	mux.HandleFunc("POST /auth/introspect", s.handleIntrospect)
	if s.queryResolve != nil {
		mux.Handle("GET /api/v1/query/endpoint", s.queryResolve)
	}
	// RFC-0011 identity: operator plane (tenants), tenant plane (users,
	// keys, grants), and the data-plane ticket handshake.
	mux.HandleFunc("GET /api/v1/cluster/tenants", s.handleTenants)
	mux.HandleFunc("POST /api/v1/cluster/tenants", s.handleTenants)
	mux.HandleFunc("DELETE /api/v1/cluster/tenants/{slug}", s.handleTenantDelete)
	mux.HandleFunc("PUT /api/v1/cluster/tenants/{slug}/settings", s.handleTenantSettingsPut)
	mux.HandleFunc("GET /api/v1/tenant/settings", s.handleTenantSettingsGet)
	mux.HandleFunc("PATCH /api/v1/cluster/tenants/{slug}", s.handleTenantRename)
	// RFC-0019 §15.5 (D-A9, amended 2026-09-13): an application manages
	// its OWN CORS origin allowlist — no scope spent, any live
	// application seat may call this about itself; the operator may read
	// or set ANY application's list with ?username=<application>.
	mux.HandleFunc("GET /api/v1/cluster/applications/origins", s.handleApplicationOrigins)
	mux.HandleFunc("PUT /api/v1/cluster/applications/origins", s.handleApplicationOrigins)
	mux.HandleFunc("GET /api/v1/tenant/members", s.handleMembers)
	mux.HandleFunc("POST /api/v1/tenant/members", s.handleMembers)
	mux.HandleFunc("PATCH /api/v1/tenant/members/{name}", s.handleMember)
	mux.HandleFunc("DELETE /api/v1/tenant/members/{name}", s.handleMember)
	mux.HandleFunc("POST /api/v1/tenant/members/{name}/password", s.handlePassword)
	mux.HandleFunc("GET /api/v1/tenant/authenticators", s.handleAuthenticators)
	mux.HandleFunc("POST /api/v1/tenant/authenticators", s.handleAuthenticators)
	mux.HandleFunc("DELETE /api/v1/tenant/authenticators/{id}", s.handleAuthenticatorDelete)
	mux.HandleFunc("POST /api/v1/tenant/authenticators/verify", s.handleVerify)
	mux.HandleFunc("POST /api/v1/tenant/enroll-tokens", s.handleEnrollTokens)
	mux.HandleFunc("POST /api/v1/tenant/enroll-tokens/revoke", s.handleEnrollTokenRevoke)
	mux.HandleFunc("GET /api/v1/tenant/invitations", s.handleInvitations)
	mux.HandleFunc("POST /api/v1/tenant/invitations", s.handleInvitations)
	mux.HandleFunc("DELETE /api/v1/tenant/invitations/{id}", s.handleInvitationDelete)
	// RFC-0031 accounts (accounts.go): the provider's id_token is the
	// bearer on /api/v1/account…; an admin acting token on the tenant plane.
	mux.HandleFunc("GET /api/v1/account", s.handleAccount)
	mux.HandleFunc("POST /api/v1/account", s.handleAccount)
	mux.HandleFunc("POST /api/v1/account/tenants", s.handleAccountTenantCreate)
	mux.HandleFunc("DELETE /api/v1/account/tenants/{slug}", s.handleAccountTenantLeave)
	mux.HandleFunc("POST /api/v1/account/invitations/redeem", s.handleAccountRedeem)
	mux.HandleFunc("GET /api/v1/tenant/person-invitations", s.handlePersonInvitations)
	mux.HandleFunc("POST /api/v1/tenant/person-invitations", s.handlePersonInvitations)
	mux.HandleFunc("DELETE /api/v1/tenant/person-invitations/{id}", s.handlePersonInvitationRevoke)
	mux.HandleFunc("GET /api/v1/tenant/graph", s.handleGraph)
	mux.HandleFunc("GET /api/v1/tenant/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/v1/tenant/grants", s.handleGrants)
	mux.HandleFunc("GET /api/v1/tenant/access/seat", s.handleSeatAccess)
	mux.HandleFunc("GET /api/v1/tenant/access/namespace", s.handleNamespaceAccess)
	mux.HandleFunc("POST /api/v1/tenant/grants", s.handleGrants)
	mux.HandleFunc("DELETE /api/v1/tenant/grants", s.handleGrants)
	mux.HandleFunc("GET /api/v1/tenant/teams", s.handleTeams)
	mux.HandleFunc("POST /api/v1/tenant/teams", s.handleTeams)
	mux.HandleFunc("PATCH /api/v1/tenant/teams/{name}", s.handleTeam)
	mux.HandleFunc("DELETE /api/v1/tenant/teams/{name}", s.handleTeam)
	mux.HandleFunc("PUT /api/v1/tenant/teams/{name}/members/{username}", s.handleTeamMember)
	mux.HandleFunc("DELETE /api/v1/tenant/teams/{name}/members/{username}", s.handleTeamMember)
	mux.HandleFunc("PUT /api/v1/tenant/teams/{name}/grants", s.handleTeamGrant)
	mux.HandleFunc("DELETE /api/v1/tenant/teams/{name}/grants", s.handleTeamGrant)
	// RFC-0019 amendment: application-managed namespaces (appnamespaces.go).
	mux.HandleFunc("POST /api/v1/tenant/namespaces", s.handleApplicationNamespaceCreate)
	mux.HandleFunc("GET /api/v1/tenant/namespaces", s.handleApplicationNamespaceList)
	mux.HandleFunc("PATCH /api/v1/tenant/namespaces/{ns}", s.handleApplicationNamespacePatch)
	mux.HandleFunc("DELETE /api/v1/tenant/namespaces/{ns}", s.handleApplicationNamespaceDelete)
	mux.HandleFunc("POST /api/v1/tenant/namespaces/{ns}/restore", s.handleApplicationNamespaceRestore)
	mux.HandleFunc("POST /auth/token", s.handleToken)
	mux.HandleFunc("POST /auth/oidc/code", s.handleOIDCCode) // the console's SSO code, redeemed here (oidccode.go)
	mux.HandleFunc("GET /auth/providers", s.handleProviders) // the trust file's public sign-in providers (providers.go)
	mux.HandleFunc("POST /auth/enroll", s.handleEnroll)
	mux.HandleFunc("GET /auth/ticket", s.handleTicket)
	mux.HandleFunc("GET /auth/ticket/pubkey", s.handleTicketPubkey)
	mux.HandleFunc("POST /api/v1/cluster/resolve/{id}", s.handleResolve)
	mux.HandleFunc("POST /api/v1/cluster/namespaces", s.handleNamespaceCreate)
	mux.HandleFunc("GET /api/v1/cluster/namespaces", s.handleNamespaceFind)
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}", s.handleNamespaceMeta)
	mux.HandleFunc("PATCH /api/v1/cluster/namespaces/{ns}", s.handleNamespaceEnrich)
	mux.HandleFunc("DELETE /api/v1/cluster/namespaces/{ns}", s.handleNamespaceDelete)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/cordon", s.handleNamespaceCordon)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/uncordon", s.handleNamespaceCordon)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/restore", s.handleNamespaceRestore)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/purge", s.handleNamespacePurge)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/durability", s.handleNamespaceDurability)
	mux.HandleFunc("PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds", s.handleAllowedKindsPut)
	mux.HandleFunc("DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds", s.handleAllowedKindsDelete)
	mux.HandleFunc("PATCH /api/v1/cluster/namespaces/{ns}/indexes", s.handleNamespaceIndexes)
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}/indexes", s.handleNamespaceIndexesDetail)
	// One index at a time (indexmanage.go): the CLI's `statefs index` verbs
	// and the home portal's Indexes panel. Same gate as the PATCH above.
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/indexes", s.handleIndexAdd)
	mux.HandleFunc("DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}", s.handleIndexDrop)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild", s.handleIndexRebuild)
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}/columns", s.handleNamespaceColumns)
	// RFC-0023: moving namespaces between tenants. Deliberately NOT in
	// clusterSeatRoutes (identity.go) — an application reaches these
	// through no door at all — and gated by authorizeConsole, NOT
	// authorizeCluster: see authorizeConsole's doc comment above for
	// why the operator console's own credential, and
	// nothing else (not the shared cluster token, not a bearer of any
	// kind), may call these three routes.
	mux.HandleFunc("POST /api/v1/cluster/namespaces/move", s.handleNamespaceMove)
	mux.HandleFunc("POST /api/v1/cluster/namespaces/move/{id}/reverse", s.handleNamespaceMoveReverse)
	mux.HandleFunc("GET /api/v1/cluster/namespaces/moves", s.handleNamespaceMoveList)
	// RFC-0036: moving a namespace to another node group. Console-only too.
	mux.HandleFunc("POST /api/v1/cluster/namespaces/{ns}/transfers", s.handleTransferCreate)
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}/transfers", s.handleTransferList)
	mux.HandleFunc("GET /api/v1/cluster/transfers/{id}", s.handleTransferGet)
	mux.HandleFunc("POST /api/v1/cluster/transfers/{id}/cancel", s.handleTransferCancel)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", s.handleGroupInstances)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/namespaces", s.handleGroupNamespaces)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/settings", s.handleGroupSettings)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/terms", s.handleTermRecords)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/terms/{term}", s.handleTermRecord)
	mux.HandleFunc("POST /api/v1/cluster/groups/{id}/promote", s.handlePromote)
	mux.HandleFunc("DELETE /api/v1/cluster/groups/{id}/instances/{iid}", s.handleDeregisterInstance)
	mux.HandleFunc("DELETE /api/v1/cluster/groups/{id}/members/{instance}/pending-deletes", s.handleReleasePendingDeletes)
	mux.HandleFunc("POST /api/v1/cluster/instances/register", s.handleInstanceRegister)
	mux.HandleFunc("POST /api/v1/cluster/instances/{id}/heartbeat", s.handleInstanceHeartbeat)

	// Operator admin verbs (token-gated).
	mux.HandleFunc("GET /api/v1/cluster/nodes/{id}", s.handleNodeDetail)
	mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/cordon", s.handleCordon)
	mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/uncordon", s.handleUncordon)
	mux.HandleFunc("DELETE /api/v1/cluster/nodes/{id}", s.handleEvict)
	mux.HandleFunc("POST /api/v1/cluster/state/{id}/repin", s.handleRepin)

	// Admission control is outermost: a flood is refused before it costs the
	// directory a query or a token verification. Keyed by the forwarded
	// client IP; the version and liveness probes are never metered.
	// A parley below its floor is refused after admission and CORS, so the
	// refusal is metered, carries the CORS headers, and is counted.
	seated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, withSeatMemo(r))
	})
	return admit.Middleware(s.RateLimiter, s.directoryIPKey, s.cors(s.instrument(s.clientFloor(seated))))
}

// originAllowed reports whether origin is permitted by the CORS allowlist.
func (s *Server) originAllowed(origin string) (string, bool) {
	for _, o := range s.CORSOrigins {
		if o == "*" {
			return origin, true // explicit dev opt-in: reflect any origin
		}
		if o == origin {
			return origin, true
		}
	}
	return "", false
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	snap := s.metrics.Snapshot(time.Now())
	// Fold in node-self-reported telemetry (resource health, NATS ingest, …) that
	// the cluster's proxy-side view cannot see.
	if pn, ok := snap["per_node"].(map[string]any); ok {
		s.nodeTel.merge(pn)
	}
	// The directory's own CPU/memory/disk sample (RFC-0020 §6.3, D-R5) —
	// the same shape a member's heartbeat carries, read the same way.
	if s.resources != nil {
		if res, ok := s.resources.Latest(); ok {
			snap["directory"] = map[string]any{"resources": res}
		}
	}
	writeJSON(w, http.StatusOK, snap)
}

// WithResources enables directory.resources on GET /api/v1/cluster/metrics
// (RFC-0020 §6.3, D-R5): the directory samples its own process the same
// way a member does, from a collector built with a nil engine hook.
func (s *Server) WithResources(c resources.Collector) { s.resources = c }

// TelemetryRequest is a node's self-reported telemetry push.
type TelemetryRequest struct {
	NodeID    string         `json:"node_id"`
	Telemetry map[string]any `json:"telemetry"`
}

// handleTelemetry ingests a node's self-reported telemetry. Token-gated like the
// other control endpoints; the data is surfaced via /cluster/metrics per_node.
func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) {
		return
	}
	var req TelemetryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.NodeID == "" {
		writeError(w, http.StatusBadRequest, "node_id is required")
		return
	}
	// Bind telemetry to a REGISTERED node: rejects spoofed/unknown node_ids and
	// bounds the telemetry map to the fleet size (no unbounded-map DoS).
	if _, ok, err := s.reg.Get(r.Context(), req.NodeID); err != nil {
		writeError(w, http.StatusInternalServerError, "telemetry failed")
		return
	} else if !ok {
		writeError(w, http.StatusNotFound, "unknown node; register first")
		return
	}
	s.nodeTel.Put(req.NodeID, req.Telemetry)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleEvents returns recent error/warn events (newest first). ?node=<id>
// filters to one node; ?node=cluster returns cluster-level events; ?limit caps.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	node := r.URL.Query().Get("node")
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > eventsCapacity {
		limit = eventsCapacity // clamp to the ring size
	}
	evs := s.events.snapshot(node, limit)
	if evs == nil {
		evs = []Event{}
	}
	writeJSON(w, http.StatusOK, evs)
}

// directoryIPKey charges a request to its forwarded client IP, skipping the
// unauthenticated liveness and version probes and the CORS preflight so
// admission control never trips a health check or a version lookup.
func (s *Server) directoryIPKey(r *http.Request) string {
	if isProbe(r) {
		return ""
	}

	return s.TrustedProxies.ForwardedIP(r)
}

// cors applies a strict CORS allowlist (no blind Origin reflection). Origins are
// echoed only if they match CLUSTER_CORS_ORIGINS; empty allowlist = no CORS.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			if allowed, ok := s.originAllowed(origin); ok {
				w.Header().Set("Access-Control-Allow-Origin", allowed)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Cluster-Token")
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- cluster-control handlers ---

// RegisterRequest is the node self-registration payload.
type RegisterRequest struct {
	NodeID  string            `json:"node_id"`
	BaseURL string            `json:"base_url"`
	Meta    map[string]string `json:"meta,omitempty"`
}

// HeartbeatRequest is the node liveness payload.
type HeartbeatRequest struct {
	NodeID string `json:"node_id"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeMachine(w, r) {
		return
	}
	var req RegisterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.NodeID == "" || req.BaseURL == "" {
		writeError(w, http.StatusBadRequest, "node_id and base_url are required")
		return
	}
	// SSRF guard: the cluster reverse-proxies client requests (including their
	// Authorization header) to base_url, so a malformed/hostile base_url could
	// turn the cluster into a confused deputy. Registration is a trusted
	// control-plane op (token-gated above); still, validate the URL shape.
	if err := s.validateBaseURL(req.BaseURL); err != nil {
		writeError(w, http.StatusBadRequest, "invalid base_url: "+err.Error())
		return
	}
	now := time.Now().UTC()
	n := cluster.Node{
		ID:            req.NodeID,
		BaseURL:       req.BaseURL,
		Status:        cluster.NodeActive,
		LastHeartbeat: now,
		RegisteredAt:  now,
		Meta:          req.Meta,
	}
	if err := s.reg.Register(r.Context(), n); err != nil {
		s.log.Error("register failed", "node_id", n.ID, "error", err)
		s.events.add("error", n.ID, "register", err.Error())
		writeError(w, http.StatusInternalServerError, "registration failed")
		return
	}
	s.metrics.incRegistration()
	s.log.Info("node registered", "node_id", n.ID, "base_url", n.BaseURL)
	writeJSON(w, http.StatusOK, map[string]string{"status": "registered", "node_id": n.ID})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeMachine(w, r) {
		return
	}
	var req HeartbeatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.NodeID == "" {
		writeError(w, http.StatusBadRequest, "node_id is required")
		return
	}
	if err := s.reg.Heartbeat(r.Context(), req.NodeID); err != nil {
		if errors.Is(err, cluster.ErrNodeNotFound) {
			writeError(w, http.StatusNotFound, "unknown node; re-register")
			return
		}
		s.log.Error("heartbeat failed", "node_id", req.NodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "heartbeat failed")
		return
	}
	s.metrics.incHeartbeat()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	nodes, err := s.reg.ListActive(r.Context())
	if err != nil {
		s.log.Error("list nodes failed", "error", err)
		writeError(w, http.StatusInternalServerError, "list nodes failed")
		return
	}
	if nodes == nil {
		nodes = []cluster.Node{}
	}
	writeJSON(w, http.StatusOK, nodes)
}

// handleStats returns cluster-wide COUNTERS for the UI dashboard. It never
// enumerates namespaces (there may be millions) — only counts via SQL.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	nodes, err := s.reg.ListActive(r.Context())
	if err != nil {
		s.log.Error("stats: list nodes failed", "error", err)
		writeError(w, http.StatusInternalServerError, "stats failed")
		return
	}
	total, err := s.dir.CountPins(r.Context())
	if err != nil {
		s.log.Error("stats: count pins failed", "error", err)
		writeError(w, http.StatusInternalServerError, "stats failed")
		return
	}
	byNode, err := s.dir.CountPinsByNode(r.Context())
	if err != nil {
		s.log.Error("stats: count pins by node failed", "error", err)
		writeError(w, http.StatusInternalServerError, "stats failed")
		return
	}
	perNode := map[string]int64{}
	for _, n := range nodes {
		perNode[n.ID] = byNode[n.ID]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active_nodes":    len(nodes),
		"total_states":    total,
		"states_per_node": perNode,
	})
}

// handleRoute is a read-only directory lookup: it reports how a namespace
// currently resolves WITHOUT placing/pinning it (so it can't be abused to grow
// the directory). Returns 404 for an unpinned namespace.
func (s *Server) handleRoute(w http.ResponseWriter, r *http.Request) {
	namespace := r.PathValue("id")
	byTicket := s.routeByTicket(r, namespace)
	if !byTicket && !s.authorizeRead(w, r) {
		return
	}

	// The seat is read before the name. A grant ticket keeps the path
	// below. A demoted token is 401 for every name, so the client
	// exchanges once. A removed seat stays the 404 of a name that is not
	// pinned. A failed lookup is 500.
	if !byTicket {
		wrote, closed := s.holdSeat(w, r)
		if wrote {
			return
		}

		if closed {
			writeError(w, http.StatusNotFound, "namespace not pinned")
			return
		}
	}

	nodeID, ok, err := s.dir.Lookup(r.Context(), namespace)
	if err != nil {
		s.log.Error("route lookup failed", "namespace", namespace, "error", err)
		writeError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	// The tenant wall (SR-32): authorizeRead admits
	// any bearer, and this answer names the namespace's primary and its
	// written position — so without this check any signed-in tenant could
	// resolve another tenant's namespace: an existence oracle plus that
	// tenant's position. The refusal is the SAME 404 an unpinned namespace
	// gets, so the route cannot be used to tell "not yours" from "not
	// there". Operator credentials and legacy tenant-less tokens pass, as
	// they do on the named-namespace route.
	if !byTicket && !s.tenantMayRoute(r, namespace) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	// The trash wall (trash.go): a deleted namespace routes only for its
	// owner, the tenant's admins and the operator; anyone else gets the
	// same 404 as a name that does not exist. A ticket minted before the
	// delete still routes until it expires (the ticket TTL).
	if !byTicket && s.trashHides(r, namespace) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	writeJSON(w, http.StatusOK, s.routeAnswer(r.Context(), namespace, nodeID))
}

// routeByTicket answers whether the request carries a grant ticket that
// verifies for THIS namespace and read, under exactly the check a member
// makes (signature, exp, MAC over the request, replay). A ticket names one
// namespace, so it is its own tenant wall: the holder may already read the
// rows, and the route answers less than that. This is how RFC-0027's
// stream proxy resolves a namespace — it holds no credential of its own
// (I-6) and resolves with the ticket of the viewer it has just verified.
// No ticket header, or minting disabled: false, and the bearer rules apply.
//
// Two things worth saying here: an
// anonymous caller can make this directory verify an Ed25519 signature per
// request by sending any ticket header — SR-28's class (no admission gate
// on the directory yet), not a new one; and the verifier's replay cache is
// per directory replica, so one signed request may be answered by each
// replica inside the skew — the answer is read-only and the holder may
// read the rows anyway, so nothing is gained by it.
func (s *Server) routeByTicket(r *http.Request, namespace string) bool {
	if s.ticketSigner == nil || r.Header.Get(ticket.HeaderTicket) == "" {
		return false
	}
	v, err := s.ticketVerifier(r.Context())
	if err != nil {
		return false
	}
	return v.Authorize(r, namespace, ticket.VerbRead, nil, time.Now()) == nil
}

// ticketVerifier builds, once, the same verifier a member builds from the
// directory's own verify key.
func (s *Server) ticketVerifier(ctx context.Context) (*ticket.Verifier, error) {
	s.ticketVerifyOnce.Do(func() {
		pub, err := s.ticketSigner.PublicKey(ctx)
		if err != nil {
			s.ticketVerifyErr = err
			return
		}
		s.ticketVerify = ticket.NewVerifier(pub, 30*time.Second)
	})
	return s.ticketVerify, s.ticketVerifyErr
}

// tenantMayRoute is the wall of the route answer: it admits only a caller
// that could mint a ticket for this namespace (handleTicket), and the
// caller's refusal is the 404 of an unpinned name.
//
//   - A seat routes a namespace of its own tenant when it could mint a read
//     or a write ticket there (mayMintTicket). A token that names a tenant
//     and no seat mints no ticket, so it routes nothing; _cluster is no
//     exception.
//   - A session that the ticket route refuses for its sponsor or its
//     credential (sessionDenial) routes nothing, a cluster seat's included.
//   - An application mints no ticket. It routes the namespaces of the
//     tenants it created (applicationMayRoute).
//   - A pin with no tenant on record routes for no seat and no application.
//   - The operator routes every namespace: a caller with no bearer that
//     authorizeRead admitted (the read, service or cluster token), a cluster
//     seat with manage, and a bearer with no tenant_id (a token from before
//     RFC-0011 v2). So does everyone when there is no identity surface.
//
// A lookup that fails refuses, never opens.
func (s *Server) tenantMayRoute(r *http.Request, namespace string) bool {
	if s.identity == nil {
		return true
	}

	claims := s.bearerClaims(r)
	if claims == nil {
		return true
	}

	id, seated := auth.IdentityFromClaims(claims)
	if id.TenantID == "" {
		return true
	}

	// Before the operator's branch: a token of _cluster with no seat mints
	// no ticket either.
	if !seated {
		return false
	}

	if d := s.sessionDenial(r.Context(), id); d != nil {
		if d.err != nil {
			s.log.Error("session check failed on route", "namespace", namespace, "error", d.err)
		}

		return false
	}

	// The seat was read in handleRoute. A removed seat already answered
	// 404, and a demotion already answered 401.

	// A cluster seat (RFC-0019: its tenant is the reserved _cluster, never
	// a customer's) is not walled by its own tenant. The operator's seat,
	// which holds manage, routes every namespace. An application routes
	// only the namespaces of the tenants it created (D-A3), the same
	// confinement as its tenant routes (confinedTenantSlug).
	if id.TenantSlug == auth.ClusterTenantSlug {
		if !confinedApplicationIdentity(id) {
			return true
		}

		return s.applicationMayRoute(r.Context(), id, namespace)
	}

	nsTenant, owner, found, err := s.identity.NamespaceOwner(r.Context(), namespace)
	if err != nil {
		s.log.Error("ownership lookup failed on route", "namespace", namespace, "error", err)
		return false
	}

	if !found || nsTenant != id.TenantID {
		return false
	}

	return s.mayMintTicket(r, id, namespace, owner)
}

// mayMintTicket answers whether a seat could mint at least one ticket for a
// namespace of its own tenant, with this key: a read ticket (cap read, and
// read or write access) or a write ticket (cap write, and write access).
// The parts are handleTicket's own (seatAccess, cluster.AccessCovers), and
// TestRouteAgreesWithTheTicket holds the two routes together. A namespace
// in the trash gives read tickets only, so a key without read routes none.
// Who sees the trash at all is trashHides' question, which handleRoute asks
// next.
//
// A running move to another group does not count: write tickets stop for a
// short time (423), but the caller keeps its access and needs the route to
// find the new group. An error refuses.
func (s *Server) mayMintTicket(r *http.Request, id auth.Identity, namespace string, owner *string) bool {
	access, err := s.seatAccess(r, id, namespace, owner)
	if err != nil {
		s.log.Error("access lookup failed on route", "namespace", namespace, "error", err)
		return false
	}

	if id.Can(auth.CapRead) && cluster.AccessCovers(access, ticket.VerbRead) {
		return true
	}

	if !id.Can(auth.CapWrite) || !cluster.AccessCovers(access, ticket.VerbWrite) {
		return false
	}

	trashed, err := s.namespaceTrashed(r.Context(), namespace)
	if err != nil {
		s.log.Error("trash lookup failed on route", "namespace", namespace, "error", err)
		return false
	}

	return !trashed
}

// applicationMayRoute answers whether an application may route a namespace:
// only when the namespace belongs to a tenant that this application created
// (D-A3). Every other namespace, an ownerless one included, gets the same
// answer as a namespace that does not exist. An error refuses.
func (s *Server) applicationMayRoute(ctx context.Context, id auth.Identity, namespace string) bool {
	nsTenant, _, found, err := s.identity.NamespaceOwner(ctx, namespace)
	if err != nil {
		s.log.Error("ownership lookup failed on route", "namespace", namespace, "error", err)
		return false
	}

	if !found || nsTenant == "" {
		return false
	}

	tenants, err := s.identity.TenantsCreatedBy(ctx, id.MembershipID)
	if err != nil {
		s.log.Error("tenants of application lookup failed on route", "namespace", namespace, "error", err)
		return false
	}

	for _, t := range tenants {
		if t.ID == nsTenant {
			return true
		}
	}

	return false
}

// RouteMember is the public view of a route answer's primary: only what a
// client needs to reach it. A route/resolve answer is TENANT-facing — any
// authenticated reader may resolve ITS OWN namespace through it — while
// cluster.Instance is OPERATOR-facing: it carries that member's marks,
// sizes, indexes and resources for EVERY namespace it holds, across every
// tenant sharing the group. Handing the full record back here would let a
// tenant's own route answer enumerate every OTHER tenant's namespace ids,
// sizes and index state on that member (SR-29). Do not widen this back to
// cluster.Instance; an operator surface that needs the full record has its
// own route: GET /api/v1/cluster/groups/{id}/instances.
type RouteMember struct {
	InstanceID string `json:"instance_id"`
	BaseURL    string `json:"base_url"`
	// ControlURL is the in-cluster control endpoint. It stays here because
	// tenant-facing flows depend on it, not only operator ones: the Go
	// client's Target.InClusterReadURL (client/client.go), used by
	// client/index.go's memberBase and by the query engine's legacy scan
	// (query/pkg/query/service.go) to read from the right pod when running
	// inside the cluster, prefers it over BaseURL.
	ControlURL string                 `json:"control_url,omitempty"`
	Role       cluster.Role           `json:"role"`
	Status     cluster.InstanceStatus `json:"status"`
}

// RouteReplica is a replica member in a route answer: the public view, plus
// how far that replica has got on THE NAMESPACE BEING RESOLVED and nothing
// about any other namespace (see RouteMember for why the full record must
// not appear here).
//
// Position is that namespace's replicated position — the rows this replica
// has durably written. It is what a client compares against a position it
// must not read behind ("at least N"): a replica is a valid target for a
// read only when its position is at or past what the caller already knows.
// A replica that has reported nothing for the namespace answers 0, which is
// never "at least N" for N > 0, so an unknown replica is never chosen by
// accident.
//
// The directory HINTS with this; it does not promise it. The number is as
// old as that member's last heartbeat, and the member itself is the only
// thing that can enforce a position bound at read time (P9/RFC-0007).
type RouteReplica struct {
	RouteMember
	Position int64 `json:"position"`
}

// routeMemberOf narrows a full instance record to the route answer's public
// view (see RouteMember).
func routeMemberOf(in cluster.Instance) RouteMember {
	return RouteMember{
		InstanceID: in.ID,
		BaseURL:    in.BaseURL,
		ControlURL: in.ControlURL,
		Role:       in.Role,
		Status:     in.Status,
	}
}

// routeAnswer builds the shared route/resolve response: the owning node,
// its liveness, and — when replication groups are enabled — the primary's
// direct path plus the leadership term (the fencing token clients cache).
func (s *Server) routeAnswer(ctx context.Context, namespace, nodeID string) map[string]any {
	out := map[string]any{"namespace": namespace, "node_id": nodeID, "status": "unknown"}
	if n, found, _ := s.reg.Get(ctx, nodeID); found {
		out["base_url"] = n.BaseURL
		out["status"] = string(n.Status)
	}

	if s.instances != nil {
		// LITE: routeMemberOf keeps five scalars of the primary; the
		// per-namespace merge PrimaryOf runs is O(namespaces) and never
		// reaches this tenant-facing answer (PERF-1).
		if primary, ok, _ := s.instances.PrimaryOfLite(ctx, nodeID); ok {
			out["primary"] = routeMemberOf(primary)
			// The node row's URL is whichever member registered last, and
			// it is never moved when that member leaves for good: after a
			// scale-down it names a host that is gone. A live primary is
			// the group's address; the row is the fallback only when the
			// group has none (found by the SR-48 kind drill).
			if primary.Status != cluster.InstanceDead && primary.BaseURL != "" {
				out["base_url"] = primary.BaseURL
			}
		}

		if replicas := s.routeReplicas(ctx, namespace, nodeID); len(replicas) > 0 {
			out["replicas"] = replicas
		}

		if term, err := s.instances.CurrentTerm(ctx, nodeID); err == nil {
			out["term"] = term
		}
	}

	return out
}

// routeReplicas lists the group's live replicas for one namespace, freshest
// first, so a client that may read a replica can choose one without asking
// the directory a second question.
//
// A DEAD replica is left out: the client has no use for a member the
// directory's own reaper has given up on. A SUSPECT one stays — liveness
// belief never re-routes (D4-10 corollary), and the caller can see the
// status and decide.
//
// It never fails the answer. A route is first of all how a client finds its
// PRIMARY, so a store error costs the replica hint and nothing else.
func (s *Server) routeReplicas(ctx context.Context, namespace, nodeID string) []RouteReplica {
	members, err := s.instances.InstancesForNamespace(ctx, nodeID, namespace)
	if err != nil {
		s.log.Warn("route replicas unavailable", "namespace", namespace, "node_id", nodeID, "error", err)
		return nil
	}

	out := make([]RouteReplica, 0, len(members))
	for _, m := range members {
		if m.Role != cluster.RoleReplica || m.Status == cluster.InstanceDead {
			continue
		}

		out = append(out, RouteReplica{RouteMember: routeMemberOf(m), Position: m.Marks[namespace].Written})
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].Position > out[j].Position })
	return out
}

// --- operator admin verbs ---

// handleNodeDetail aggregates a node + its pin count + reported telemetry +
// recent events in one call (for the console drill-in).
func (s *Server) handleNodeDetail(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	id := r.PathValue("id")
	n, ok, err := s.reg.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "unknown node")
		return
	}
	var pins int64
	if byNode, err := s.dir.CountPinsByNode(r.Context()); err == nil {
		pins = byNode[id]
	}
	reported, _ := s.nodeTel.get(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"node":          n,
		"pinned_states": pins,
		"reported":      reported,
		"recent_events": s.events.snapshot(id, 50),
	})
}

func (s *Server) handleCordon(w http.ResponseWriter, r *http.Request) {
	s.setNodeStatus(w, r, cluster.NodeDraining, "cordon", "cordoned — no new placements")
}
func (s *Server) handleUncordon(w http.ResponseWriter, r *http.Request) {
	s.setNodeStatus(w, r, cluster.NodeActive, "uncordon", "uncordoned — accepting placements")
}

func (s *Server) setNodeStatus(w http.ResponseWriter, r *http.Request, status cluster.NodeStatus, kind, msg string) {
	if !s.authorizeCluster(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.reg.SetStatus(r.Context(), id, status); err != nil {
		if errors.Is(err, cluster.ErrNodeNotFound) {
			writeError(w, http.StatusNotFound, "unknown node")
			return
		}
		s.log.Error(kind+" failed", "node_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, kind+" failed")
		return
	}
	s.events.add("warn", id, kind, msg)
	writeJSON(w, http.StatusOK, map[string]string{"status": kind + "ed", "node_id": id})
}

// handleEvict removes a node from the registry. Refuses if it still owns pins
// (those states would be stranded) unless ?force=true.
func (s *Server) handleEvict(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) {
		return
	}
	id := r.PathValue("id")
	if r.URL.Query().Get("force") != "true" {
		if byNode, err := s.dir.CountPinsByNode(r.Context()); err == nil && byNode[id] > 0 {
			writeError(w, http.StatusConflict,
				"node still owns pins; repin them or pass ?force=true")
			return
		}
	}
	if err := s.reg.Remove(r.Context(), id); err != nil {
		s.log.Error("evict failed", "node_id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "evict failed")
		return
	}
	s.metrics.prune(id)
	s.nodeTel.delete(id)
	s.events.add("warn", id, "evict", "node evicted from cluster")
	writeJSON(w, http.StatusOK, map[string]string{"status": "evicted", "node_id": id})
}

// RepinRequest moves a namespace to a different node.
type RepinRequest struct {
	NodeID string `json:"node_id"`
	// WithoutData is required and must be true (RFC-0036 §5.6): repin
	// changes the owner group and copies NO data, so the new owner is empty.
	// Moving the data is a transfer.
	WithoutData bool `json:"without_data"`
}

// handleRepin moves a single namespace to a target node (operator recovery).
// The target must be a registered node.
func (s *Server) handleRepin(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) {
		return
	}
	namespace := r.PathValue("id")
	var req RepinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.NodeID == "" {
		writeError(w, http.StatusBadRequest, "node_id is required")
		return
	}
	if !req.WithoutData {
		writeError(w, http.StatusBadRequest, `repin copies no data; send "without_data": true to confirm, or use a transfer to move the data`)
		return
	}
	if s.refuseIfTransferring(w, r, namespace) {
		return
	}
	if _, ok, err := s.reg.Get(r.Context(), req.NodeID); err != nil {
		writeError(w, http.StatusInternalServerError, "repin failed")
		return
	} else if !ok {
		writeError(w, http.StatusBadRequest, "target node is not registered")
		return
	}
	if err := s.dir.Repin(r.Context(), namespace, req.NodeID); err != nil {
		if errors.Is(err, cluster.ErrNamespaceDeleting) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}

		if errors.Is(err, cluster.ErrTargetHasLeftover) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": refuseTargetLeftover})
			return
		}

		s.log.Error("repin failed", "namespace", namespace, "node_id", req.NodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "repin failed")
		return
	}
	s.events.add("warn", req.NodeID, "repin", "namespace "+namespace+" repinned")
	writeJSON(w, http.StatusOK, map[string]string{"status": "repinned", "namespace": namespace, "node_id": req.NodeID})
}

// --- resolve (the placing lookup) ---

// handleResolve: POST /api/v1/cluster/resolve/{id} — resolve a namespace to
// its owning node, PLACING it on first sight (idempotent, race-safe: every
// concurrent first-writer converges on one winner). This is a writer's
// first call for a new namespace; afterwards it caches the answer and only
// returns here when fencing tells it the answer went stale. The read-only
// twin is GET route/{id}, which never places (so reads cannot grow the
// directory). POST + the control token because placement WRITES a pin.
func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) {
		return
	}

	namespace := r.PathValue("id")
	if namespace == "" {
		writeError(w, http.StatusBadRequest, "missing namespace")
		return
	}
	if s.MaxNamespaceLen > 0 && len(namespace) > s.MaxNamespaceLen {
		writeError(w, http.StatusRequestURITooLong, "namespace too long")
		return
	}

	// SR-39: resolve is the write path's first-writer pin, so a name is
	// born here too. The wall applies only to a name that is NOT pinned
	// yet: a namespace that predates it keeps resolving for its writers.
	if s.identity != nil {
		if _, _, exists, err := s.identity.NamespaceOwner(r.Context(), namespace); err != nil {
			s.writeInternal(w, r, err)
			return
		} else if !exists && s.refuseBadNamespaceName(w, namespace) {
			return
		}
	} else if s.refuseBadNamespaceName(w, namespace) {
		return
	}

	// A cordoned namespace refuses NEW writers here (423): resolve is the
	// write path's entry; reads route via GET route/{id}, untouched.
	if s.scopes != nil {
		if meta, ok, _ := s.scopes.NamespaceMetaOf(r.Context(), namespace); ok && meta.Cordoned {
			writeError(w, http.StatusLocked, "namespace is cordoned (writes frozen)")
			return
		}
	}

	node, err := s.router.Resolve(r.Context(), namespace)
	if err != nil {
		// Placement failure (no live nodes / owner unavailable) — a
		// cluster-level error worth surfacing in the events feed.
		s.events.add("error", "", "route", "resolve "+namespace+": "+err.Error())
		writeError(w, statusFor(err), err.Error())
		return
	}

	writeJSON(w, http.StatusOK, s.routeAnswer(r.Context(), namespace, node.ID))
}

// handleInfo answers the console's "open the cluster" view: the
// deployment's configuration plus the backing store's structure.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}

	info := s.Info
	if info == nil {
		info = map[string]any{}
	}

	out := map[string]any{"config": info}
	if s.DescribeStore != nil {
		if st, err := s.DescribeStore(r.Context()); err == nil {
			out["store"] = st
		}
	}

	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz reports whether THIS pod can serve, and nothing about what
// it shares with its replicas. The rule:
// readiness keyed on a shared dependency ejects every replica together, so
// a slow Postgres would turn into "connection refused" for every caller
// instead of a handler's own 503 — a full outage made out of a slow one.
// So the status is 200 whenever the process is serving, and the store's
// state rides along as a field, pinged under a bound of the handler's own:
// "ok", or the class of what went wrong, for an operator or a dashboard
// to read, never for the kubelet to act on.
//
// Why the bound and the slack in the chart still matter: one probe on a pod once took
// over kubelet's default 1 s (this handler also ran ListActive, a full query,
// on every probe) and the pod was pulled from the Service, resetting every
// connection in flight to it. A probe must cost a ping, and a ping must
// never be the thing that decides.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	store := "ok"
	if s.Readiness != nil {
		ctx, cancel := context.WithTimeout(r.Context(), readinessBound)
		defer cancel()
		if err := s.Readiness(ctx); err != nil {
			s.log.Warn("store ping failed on readiness", "error", err)
			store = "not-ok"
			if errors.Is(err, context.DeadlineExceeded) {
				store = "slow"
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "store": store})
}

// readinessBound is the most a readiness ping may take before the pod
// says not-ready itself, rather than letting the kubelet's timeout decide.
const readinessBound = 2 * time.Second

// RecordEvent appends to the cluster event feed. Exported so background loops
// (e.g. the reaper) can surface operational events to the console.
func (s *Server) RecordEvent(level, node, kind, msg string) {
	s.events.add(level, node, kind, msg)
}

// authorizeCluster gates cluster-control endpoints with the cluster
// credential (an open credential — dev mode — verifies everything), or a
// bearer cluster seat holding write or manage (RFC-0015 §3's operator
// token, RFC-0019 §6.3): nodes, groups, cordon, evict, register,
// heartbeat, telemetry, resolve, repin — every route on this gate except
// the tenant-management ones — handleTenants, handleTenantRename and
// handleTenantDelete — which use authorizeClusterScope instead. An application's scopes are
// never write or manage, so it never passes here — exactly I-1's "never a
// tenant seat, never is_admin, its reach is exactly its scopes."
//
// R7 (RFC-0019 §14 review): a VALID cluster-seat bearer that simply lacks
// write/manage answers 403, not 401 — the same rule authorizeClusterScope
// already applied, so the three cluster doors agree on what "your
// credential checks out, it just doesn't reach this far" means. 401 stays
// for an invalid or absent credential (no cluster token, no bearer, or a
// bearer outside _cluster altogether).
func (s *Server) authorizeCluster(w http.ResponseWriter, r *http.Request) bool {
	if s.cluster.Verify(r) {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantSlug != postgres.ClusterTenantSlug {
		writeError(w, http.StatusUnauthorized, "invalid cluster token")
		return false
	}

	if s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
		return false
	}

	if id.Can(auth.CapWrite) || id.Can(auth.CapManage) {
		return true
	}

	writeError(w, http.StatusForbidden, "this credential lacks the write or manage capability")
	return false
}

// authorizeClusterScope gates the cluster-plane routes that need a named
// scope or capability rather than authorizeCluster's write-or-manage
// floor (RFC-0019 §6.3, handleTenants; and, since R7, handleTenantDelete
// with auth.CapManage — the one former authorizeClusterManage gated): the
// cluster credential is always allowed (unbounded — answers
// isOperator=true), or a bearer cluster seat holding the named
// capability. Refusals are already written to w; the returned Identity is
// the zero value when isOperator is true.
func (s *Server) authorizeClusterScope(w http.ResponseWriter, r *http.Request, scope string) (id auth.Identity, isOperator, ok bool) {
	if s.cluster.Verify(r) {
		return auth.Identity{}, true, true
	}

	id, ok = auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantSlug != postgres.ClusterTenantSlug {
		writeError(w, http.StatusUnauthorized, "invalid cluster token")
		return auth.Identity{}, false, false
	}

	if s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
		return auth.Identity{}, false, false
	}

	if !id.Can(scope) {
		writeError(w, http.StatusForbidden, "this credential lacks the "+scope+" capability")
		return auth.Identity{}, false, false
	}

	return id, false, true
}

// validateBaseURL rejects base URLs that aren't a plain http(s) endpoint and,
// unless AllowPrivateNodes is set, that resolve to loopback/link-local/private
// ranges. The cluster reverse-proxies client requests (incl. the forwarded
// Authorization header) to base_url, so an attacker-controlled internal/metadata
// host (e.g. http://169.254.169.254/) is an SSRF + token-exfiltration vector.
func (s *Server) validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errURL("unparseable url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errURL("scheme must be http or https")
	}
	if u.Hostname() == "" {
		return errURL("missing host")
	}
	if u.User != nil {
		return errURL("must not contain credentials")
	}
	if s.AllowPrivateNodes {
		return nil
	}
	host := u.Hostname()
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, rerr := net.LookupIP(host)
		if rerr != nil || len(resolved) == 0 {
			return errURL("host does not resolve")
		}
		ips = resolved
	}
	for _, ip := range ips {
		if isDisallowedIP(ip) {
			return errURL("host resolves to a private/loopback/link-local address (set CLUSTER_ALLOW_PRIVATE_NODES for trusted networks)")
		}
	}
	return nil
}

// isDisallowedIP reports whether ip is loopback, link-local, or private/ULA —
// the ranges that make an SSRF/metadata target.
func isDisallowedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsPrivate() || ip.IsUnspecified()
}

// authorizeMachine gates the routes only a MEMBER calls — node and
// instance register, and their heartbeats (SR-33, security review
// 2026-09-25, from the 2026-09-21 code review's SEC-DIR-3). These routes
// take the URLs the directory will later dial with the cluster token
// attached (switchover, delete, cordon, durability, the bootstrap
// reads), so they accept the machine credential only: never a bearer,
// however capable. Before this, authorizeCluster admitted a `_cluster`
// write bearer here, so a tenant-plane credential could register an
// instance with any control_url and be handed the fleet credential on
// the next fan-out — SR-1's token to a bearer, and a plain SSRF.
func (s *Server) authorizeMachine(w http.ResponseWriter, r *http.Request) bool {
	if s.cluster.Verify(r) {
		return true
	}

	// A bearer, however capable, is told why; anything else reads as the
	// missing or wrong token it is.
	if r.Header.Get("Authorization") != "" {
		writeError(w, http.StatusForbidden, "this route takes the cluster credential only")
		return false
	}

	writeError(w, http.StatusUnauthorized, "invalid cluster token")
	return false
}

// validateMemberURL is what a member may advertise as a base or control
// URL: http or https, a host, no credentials. It does NOT run the
// private-range check validateBaseURL applies to a node's public base
// URL, because a control URL is by design the member's pod address.
func validateMemberURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errURL("unparseable url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errURL("scheme must be http or https")
	}
	if u.Hostname() == "" {
		return errURL("missing host")
	}
	if u.User != nil {
		return errURL("must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errURL("must not carry a query or fragment")
	}
	return nil
}

// authorizeRead gates read endpoints when ReadToken is set: the operator
// token OR any authenticated bearer passes (what a bearer may then SEE is
// the scope layer's concern) — naked requests are refused. Without this
// bearer branch a deployment must leave reads open, because a
// token-only gate would lock customers out of their own listings.
//
// "The scope layer's concern" is only true when the handler actually HAS
// a scope layer to apply — a route that narrows its answer to the
// caller's own tenant AFTER this gate passes (handleNamespaceMeta,
// handleNamespaceFind, and requireOperatorRead's isOperatorCaller check
// in indexes.go). A route whose body hands back every tenant's records
// with nothing narrowing them belongs on authorizeOperatorRead instead
// (SR-30) — see that gate's doc comment for why.
func (s *Server) authorizeRead(w http.ResponseWriter, r *http.Request) bool {
	if !s.Read.Enabled() || s.Read.Verify(r) {
		return true
	}

	if s.Service.Enabled() && s.Service.Verify(r) {
		return true
	}

	if s.bearerClaims(r) != nil {
		return true
	}

	writeError(w, http.StatusUnauthorized, "authentication required")
	return false
}

// authorizeOperatorRead gates read routes whose body does NOT narrow by
// the caller's tenant: full instance records, whole-group namespace
// listings, term/promotion history, the raw event feed, and fleet
// topology/telemetry (SR-30, found 2026-09-20 by the endpoint audit the
// owner ordered — the same class as SR-29's route answer, on more
// routes). authorizeRead's bearer-passes-everything branch is safe only
// when the handler narrows what it hands back afterward; these routes
// don't, so under authorizeRead any signed-in tenant could read every
// OTHER tenant's namespaces, sizes, internal addresses and index state —
// an operator record reaching a tenant. Rule for future routes: if the
// body doesn't narrow by the caller's tenant, gate it here, not on
// authorizeRead.
//
// Order: the cluster token or a _cluster manage seat (isOperatorCaller)
// is the operator's own credential and always passes. The read token and
// the service token — both operator-issued, narrower credentials a
// dashboard or another statefs service can hold — pass next. Any OTHER
// bearer (a tenant member, a tenant admin, or an application) is refused
// with 403 even on a deployment that never configured the read token,
// because that bearer is not an operator credential no matter what — the
// same fail-closed answer isOperatorCaller already gives applications
// and bare write-only cluster seats. Only a caller presenting NO bearer
// at all falls through to the open-plane default: with no read token
// configured (development, auth off) it is allowed, exactly as
// authorizeRead treats an anonymous caller today; otherwise 401.
func (s *Server) authorizeOperatorRead(w http.ResponseWriter, r *http.Request) bool {
	if s.cluster.Verify(r) {
		return true
	}

	// A cluster seat that holds manage is the operator only while the
	// seat is live. A removed seat, a demotion and a failed lookup are
	// written here. Any other bearer is refused below.
	if id, ok := auth.IdentityFromClaims(s.bearerClaims(r)); ok && id.TenantSlug == postgres.ClusterTenantSlug && id.Can(auth.CapManage) {
		if s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
			return false
		}
	}

	if s.isOperatorCaller(r) {
		return true
	}

	if s.Read.Enabled() && s.Read.Verify(r) {
		return true
	}

	if s.Service.Enabled() && s.Service.Verify(r) {
		return true
	}

	if s.bearerClaims(r) != nil {
		writeError(w, http.StatusForbidden, "operator credential required")
		return false
	}

	if !s.Read.Enabled() {
		return true
	}

	writeError(w, http.StatusUnauthorized, "authentication required")
	return false
}

// consoleTokenHeader carries the operator console's own credential
// (RFC-0023) — deliberately a DIFFERENT header from clustercred.Header
// (X-Cluster-Token), so the shared machine credential every member and
// the query pod hold (SR-1) can never satisfy this gate by accident, and
// so the console's own nginx can inject this one header without
// disturbing the X-Cluster-Token it already injects on every proxied call.
const consoleTokenHeader = "X-Console-Token"

// MinConsoleTokenLen is the fail-closed floor (item 2 of the owner's
// ruling): a token shorter than this is treated the same as no token at
// all — configured wrong is not configured, and there is no dev-mode
// fallback for a route that re-tenants namespaces in bulk.
const MinConsoleTokenLen = 32

// authorizeConsole gates the three RFC-0023 namespace-move routes
// (POST .../namespaces/move, .../move/{id}/reverse, GET .../namespaces/moves)
// to the operator console credential ALONE:
// only the operator console may call them, gated by the operator's own
// username and password. The console's own sign-in (the ingress the
// console sits behind) already IS that operator credential, and there is
// no second sign-in; it is the most privileged credential on the
// cluster.
//
// This is why the gate here is a credential of its OWN — not
// authorizeCluster, which every OTHER operator route under
// /api/v1/cluster/namespaces uses, and not a bearer/acting-token check
// at all: authorizeCluster accepts the shared cluster token, which is
// held by every member pod and the query pod (security ledger SR-1) and
// is what the console's own nginx already injects on every proxied
// call — the very artifact this route must not trust — and there is no
// per-operator identity to check a bearer against (the console's own
// login is one shared operator credential, not individual accounts), so
// there is nothing an acting-token gate would even verify beyond "some
// _cluster seat", which the write-only node-plane floor (RFC-0015 §3)
// already shows is too wide a door for a route that re-tenants
// namespaces in bulk.
//
// Fail CLOSED, not open (item 2): an unset or too-short ConsoleToken
// answers 503 rather than falling back to "anyone may call this" — a
// deployment that never configured a console credential has simply not
// turned this feature on. The shared cluster token, a _cluster seat
// bearer, a tenant admin bearer, and an application bearer are every one
// of them refused (403, console_only) when presented in place of — or
// alongside — a missing or wrong console token: the console's own nginx
// injects X-Cluster-Token on every call it proxies regardless of route,
// so a real request from ANYWHERE ELSE will often carry one, and it must
// never be mistaken for permission. Missing every credential at all
// (including a wrong console token, which is the same as none) answers
// 401.
func (s *Server) authorizeConsole(w http.ResponseWriter, r *http.Request) bool {
	if len(s.ConsoleToken) < MinConsoleTokenLen {
		writeErrorCode(w, http.StatusServiceUnavailable, "console_credential_unset",
			"namespace move is not enabled on this directory")
		return false
	}

	presented := r.Header.Get(consoleTokenHeader)
	if presented != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(s.ConsoleToken)) == 1 {
		return true
	}

	// Any OTHER credential PRESENTED on the request is what turns a bare
	// "you're not authenticated" into "you ARE authenticated as
	// something, and that something is not enough" — the cluster token
	// header every proxied call already carries (Presented checks only
	// that the header is there, never that it verifies — an OPEN cluster
	// credential's Verify would otherwise answer true for every request,
	// dev-mode or not, and turn every 401 below into a 403), or a bearer
	// of any kind.
	if clustercred.Presented(r) || s.bearerClaims(r) != nil {
		writeErrorCode(w, http.StatusForbidden, "console_only",
			"this action is available from the operator console only")
		return false
	}

	writeError(w, http.StatusUnauthorized, "console credential required")
	return false
}

// authorizeService gates service-plane endpoints (introspect): the operator
// token or the limited service token.
func (s *Server) authorizeService(w http.ResponseWriter, r *http.Request) bool {
	if s.cluster.Verify(r) {
		return true
	}

	if s.Service.Enabled() && s.Service.Verify(r) {
		return true
	}

	writeError(w, http.StatusUnauthorized, "invalid service token")
	return false
}

type errURL string

func (e errURL) Error() string { return string(e) }

// statusFor maps domain errors to HTTP status codes.
func statusFor(err error) int {
	switch {
	case errors.Is(err, cluster.ErrNoNodes),
		errors.Is(err, cluster.ErrNodeUnavailable),
		errors.Is(err, cluster.ErrNoCandidates):
		return http.StatusServiceUnavailable
	case errors.Is(err, cluster.ErrNamespaceDeleting):
		return http.StatusConflict // RFC-0029 I-6
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// writeInternal answers an unexpected (500) failure with a generic body —
// never the store or driver text, which can carry table names, DSNs or
// other detail a caller has no business seeing (SR-17) — and logs the
// real error, with the request that triggered it, for whoever reads the
// logs next.
func (s *Server) writeInternal(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("internal error", "method", r.Method, "path", r.URL.Path, "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// statusRecorder captures the proxied response status so the handler can act on
// it (e.g. unpin after a successful DELETE) while still streaming to the client.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status = code
		r.wrote = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	return r.ResponseWriter.Write(b)
}

// Flush forwards flushes so the reverse proxy can stream.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
