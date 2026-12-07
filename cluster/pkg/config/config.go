// Package config loads cluster configuration from the environment (house style:
// env-only, no viper).
package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all cluster configuration.
type Config struct {
	Port               string        // HTTP listen port
	DSN                string        // Postgres DSN; empty → in-memory directory
	NodeTTL            time.Duration // heartbeat staleness before a node is marked DOWN
	SweepInterval      time.Duration // reaper cadence
	InstanceSuspectTTL time.Duration // instance heartbeat staleness before SUSPECT
	InstanceDeadTTL    time.Duration // SUSPECT duration before DEAD (triggers promotion)
	InstancePurgeTTL   time.Duration // DEAD duration before the roster row is PURGED (releases WAL retention; generous by design — dying is not leaving)
	RegisterToken      string
	AuthUsersJSON      string // static demo/break-glass users: [{"username","password","claims":{}}]
	AuthJWTSecret      string // HS256 secret for login-minted tokens ("" = auth disabled)        // shared secret for control endpoints (empty → dev-open)
	AuthOIDCConfig     string // AUTH_OIDC_CONFIG: path to the trusted id_token issuers file (auth/oidcconfig.go); "" = none
	ReadToken          string // optional secret to gate read endpoints (empty → open)
	ServiceToken       string // limited service-to-service token (introspect + reads only)
	// ConsoleToken gates RFC-0023's namespace-move routes to the operator
	// console alone. Unlike every other token
	// above, empty (or shorter than 32 characters) does NOT mean open —
	// see api.Server.authorizeConsole — it means those three routes
	// answer 503 until an operator configures one.
	ConsoleToken      string
	MinClientVersions string // raw MIN_CLIENT_VERSIONS ("parley=0.3.17,acme-app=1.2.0"); parsed once by api.ParseMinClientVersions
	VaultSecret       string // service KEK: seals vault-stored key material; enables identity + ticket minting ("" = disabled)
	PlacementReplicas int    // consistent-hash virtual nodes (0 → default)
	MaxBodyBytes      int64  // cap on control-endpoint request bodies
	LogLevel          string // DEBUG|INFO|WARN|ERROR

	// Security
	DevMode           bool     // allow running without a token (else startup fails closed)
	AllowPrivateNodes bool     // permit node base_url on loopback/link-local/private ranges
	CORSOrigins       []string // allowed browser origins ("*" = reflect any; empty = none)
	MaxNamespaceLen   int      // reject namespaces longer than this

	// HTTP server timeouts
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration

	// Postgres pool + stats cache
	DBMaxOpenConns int
	DBMaxIdleConns int
	DBConnMaxLife  time.Duration
	StatsCacheTTL  time.Duration // cache /stats counts to avoid per-poll full scans

	AccessLog bool // emit a structured access log line per request
}

// Load reads config from the environment with sensible defaults.
func Load() Config {
	return Config{
		Port:               env("PORT", "9000"),
		DSN:                env("DSN", ""),
		NodeTTL:            durEnv("NODE_TTL", 30*time.Second),
		SweepInterval:      durEnv("SWEEP_INTERVAL", 10*time.Second),
		InstanceSuspectTTL: durEnv("INSTANCE_SUSPECT_TTL", 15*time.Second),
		InstanceDeadTTL:    durEnv("INSTANCE_DEAD_TTL", 45*time.Second),
		InstancePurgeTTL:   durEnv("INSTANCE_PURGE_TTL", 15*time.Minute),
		RegisterToken:      env("CLUSTER_REGISTER_TOKEN", ""),
		AuthUsersJSON:      env("AUTH_USERS", ""),
		AuthJWTSecret:      env("AUTH_JWT_SECRET", ""),
		AuthOIDCConfig:     env("AUTH_OIDC_CONFIG", ""),
		ReadToken:          env("CLUSTER_READ_TOKEN", ""),
		ServiceToken:       env("CLUSTER_SERVICE_TOKEN", ""),
		ConsoleToken:       env("CONSOLE_TOKEN", ""),
		MinClientVersions:  env("MIN_CLIENT_VERSIONS", ""),
		VaultSecret:        env("CLUSTER_VAULT_SECRET", ""),
		PlacementReplicas:  intEnv("PLACEMENT_REPLICAS", 0),
		MaxBodyBytes:       int64Env("MAX_BODY_BYTES", 1<<20), // 1 MiB
		LogLevel:           env("LOG_LEVEL", "INFO"),

		DevMode:           boolEnv("CLUSTER_DEV_MODE", false),
		AllowPrivateNodes: boolEnv("CLUSTER_ALLOW_PRIVATE_NODES", false),
		CORSOrigins:       listEnv("CLUSTER_CORS_ORIGINS", nil),
		MaxNamespaceLen:   intEnv("MAX_NAMESPACE_LEN", 512),

		ReadTimeout:  durEnv("HTTP_READ_TIMEOUT", 30*time.Second),
		WriteTimeout: durEnv("HTTP_WRITE_TIMEOUT", 120*time.Second),
		IdleTimeout:  durEnv("HTTP_IDLE_TIMEOUT", 120*time.Second),

		DBMaxOpenConns: intEnv("DB_MAX_OPEN_CONNS", 10),
		DBMaxIdleConns: intEnv("DB_MAX_IDLE_CONNS", 5),
		DBConnMaxLife:  durEnv("DB_CONN_MAX_LIFETIME", 30*time.Minute),
		StatsCacheTTL:  durEnv("STATS_CACHE_TTL", 3*time.Second),

		AccessLog: boolEnv("ACCESS_LOG", false),
	}
}

func boolEnv(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func listEnv(key string, def []string) []string {
	v := os.Getenv(key)
	if v == "" {
		return def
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

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func intEnv(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func int64Env(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func durEnv(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
