package engine

import (
	"os"
	"strconv"
	"time"
)

// ApplyEnv overlays STATEFS_* environment variables onto a Config. It is the
// single place env wiring lives so both the CLI and any embedding service
// (statefs-node) configure the engine — including the active-segment WAL —
// identically. Unset variables leave the field untouched.
//
//	STATEFS_LOCAL_PATH          string
//	STATEFS_MANIFEST_PATH       string
//	STATEFS_MAX_ROWS_PER_FILE   int
//	STATEFS_FLUSH_THRESHOLD     int
//	STATEFS_WAL_ENABLED         bool   (1/true/yes/on)
//	STATEFS_WAL_SYNC            string (always|interval|rotate|off)
//	STATEFS_WAL_SYNC_INTERVAL    duration (e.g. 500ms)
//	STATEFS_SEGMENT_MAX_BYTES    int64
//	STATEFS_SEGMENT_MAX_AGE      duration (e.g. 30s)
//	STATEFS_MEMTABLE_MAX_BYTES   int64
//	STATEFS_MATERIALIZE_INCLUDE_TAIL bool
func ApplyEnv(cfg Config) Config {
	if v := os.Getenv("STATEFS_LOCAL_PATH"); v != "" {
		cfg.LocalPath = v
	}
	if v := os.Getenv("STATEFS_MANIFEST_PATH"); v != "" {
		cfg.ManifestPath = v
	}
	if v, ok := intEnv("STATEFS_MAX_ROWS_PER_FILE"); ok {
		cfg.MaxRowsPerFile = v
	}
	if v, ok := intEnv("STATEFS_FLUSH_THRESHOLD"); ok {
		cfg.FlushThreshold = v
	}
	if v, ok := boolEnv("STATEFS_WAL_ENABLED"); ok {
		cfg.WALEnabled = v
	}
	if v := os.Getenv("STATEFS_WAL_SYNC"); v != "" {
		cfg.WALSync = v
	}
	if v, ok := durEnv("STATEFS_WAL_SYNC_INTERVAL"); ok {
		cfg.WALSyncInterval = v
	}
	if v, ok := int64Env("STATEFS_SEGMENT_MAX_BYTES"); ok {
		cfg.SegmentMaxBytes = v
	}
	if v, ok := durEnv("STATEFS_SEGMENT_MAX_AGE"); ok {
		cfg.SegmentMaxAge = v
	}
	if v, ok := int64Env("STATEFS_MEMTABLE_MAX_BYTES"); ok {
		cfg.MemtableMaxBytes = v
	}
	if v, ok := boolEnv("STATEFS_MATERIALIZE_INCLUDE_TAIL"); ok {
		cfg.MaterializeIncludeTail = v
	}
	return cfg
}

// intEnv reads an int env var. ok is false when the variable is unset or
// unparsable, so the caller leaves the config field untouched.
func intEnv(key string) (int, bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// int64Env reads an int64 env var; ok is false when unset or unparsable.
func int64Env(key string) (int64, bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// boolEnv reads a bool env var, accepting exactly 1/true/TRUE/True/yes/on as
// true and 0/false/FALSE/False/no/off as false. ok is false for anything else,
// including unset.
func boolEnv(key string) (bool, bool) {
	switch os.Getenv(key) {
	case "1", "true", "TRUE", "True", "yes", "on":
		return true, true
	case "0", "false", "FALSE", "False", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// durEnv reads a time.Duration env var (Go duration syntax, e.g. "500ms");
// ok is false when unset or unparsable.
func durEnv(key string) (time.Duration, bool) {
	s := os.Getenv(key)
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, false
	}
	return d, true
}
