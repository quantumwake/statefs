package engine

import (
	"strings"
	"testing"
	"time"
)

func TestConfigValidateAcceptsValid(t *testing.T) {
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig should be valid: %v", err)
	}
	// WAL + wal-floor is a valid combination.
	cfg := DefaultConfig()
	cfg.WALEnabled = true
	cfg.WALSync = "interval"
	cfg.MemtableMode = "wal-floor"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("WAL + wal-floor should be valid: %v", err)
	}
	// Zero "default/disabled" knobs are valid.
	cfg = DefaultConfig()
	cfg.MaxRowsPerFile = 0
	cfg.SegmentMaxBytes = 0
	cfg.MaxPendingSegments = 0
	cfg.SealWorkers = 0
	cfg.MaterializePrefetchConcurrency = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero default knobs should be valid: %v", err)
	}
	// IndexIdleClose is the one duration where a NEGATIVE value is
	// meaningful rather than a mistake: zero means "unset, take the
	// default", so "never close an index store" has to be spelled some
	// other way (see the field's own doc comment). Validate must let it
	// through, which is why it is absent from the negative-duration table.
	cfg = DefaultConfig()
	cfg.IndexIdleClose = -1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a negative IndexIdleClose means never close, not an error: %v", err)
	}
}

func TestConfigValidateRejects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string // substring the error must mention
	}{
		{"empty LocalPath", func(c *Config) { c.LocalPath = "" }, "LocalPath"},
		{"empty ManifestPath", func(c *Config) { c.ManifestPath = "" }, "ManifestPath"},
		{"bad WALSync", func(c *Config) { c.WALSync = "sometimes" }, "WALSync"},
		{"bad MemtableMode", func(c *Config) { c.MemtableMode = "spill" }, "MemtableMode"},
		{"wal-floor without WAL", func(c *Config) { c.WALEnabled = false; c.MemtableMode = "wal-floor" }, "wal-floor"},
		{"negative SegmentMaxBytes", func(c *Config) { c.SegmentMaxBytes = -1 }, "SegmentMaxBytes"},
		{"negative MaxPendingSegments", func(c *Config) { c.MaxPendingSegments = -1 }, "MaxPendingSegments"},
		{"negative prefetch", func(c *Config) { c.MaterializePrefetchConcurrency = -5 }, "MaterializePrefetchConcurrency"},
		{"percent over 100", func(c *Config) { c.DiskCacheMinFreePercent = 150 }, "DiskCacheMinFreePercent"},
		{"negative interval", func(c *Config) { c.WALSyncInterval = -time.Second }, "WALSyncInterval"},
		{"negative BlockLoadBudgetBytes", func(c *Config) { c.BlockLoadBudgetBytes = -1 }, "BlockLoadBudgetBytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q should mention %q", err.Error(), tc.want)
			}
		})
	}
}

func TestNewEngineRejectsInvalidConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ManifestPath = ":memory:"
	cfg.WALSync = "bogus" // invalid → must fail before touching disk
	e, err := NewEngine(cfg, nil)
	if err == nil {
		if e != nil {
			e.Close()
		}
		t.Fatal("NewEngine should reject an invalid config")
	}
	if !strings.Contains(err.Error(), "invalid config") {
		t.Fatalf("error %q should be wrapped as 'invalid config'", err.Error())
	}
}
