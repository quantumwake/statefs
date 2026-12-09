package node

// config_test.go pins Config.withDefaults' own defaulting rules directly —
// no engine or directory I/O is needed since withDefaults only checks
// Engine/Directory for nil, never calls into them.

import (
	"testing"
	"time"

	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

// minimalConfig answers a Config that passes withDefaults' required-field
// check with the fewest possible fixtures — a zero-value Engine and
// directory.Client satisfy "non-nil", which is all withDefaults asks of
// them.
func minimalConfig() Config {
	return Config{GroupID: "g", InstanceID: "i", Engine: &engine.Engine{}, Directory: &directory.Client{}}
}

// TestConfigFeedIdleEvictDefaults: the zero value (an operator naming
// nothing) takes DefaultFeedIdleEvict — see FeedIdleEvict's own doc
// comment for why zero cannot instead mean "never".
func TestConfigFeedIdleEvictDefaults(t *testing.T) {
	cfg := minimalConfig()
	if err := cfg.withDefaults(); err != nil {
		t.Fatalf("withDefaults: %v", err)
	}

	if cfg.FeedIdleEvict != DefaultFeedIdleEvict {
		t.Errorf("FeedIdleEvict = %v, want %v", cfg.FeedIdleEvict, DefaultFeedIdleEvict)
	}

	if DefaultFeedIdleEvict != 5*time.Minute {
		t.Errorf("DefaultFeedIdleEvict = %v, want 5m", DefaultFeedIdleEvict)
	}
}

// TestConfigFeedIdleEvictNegativeMeansNever: a negative value is left
// alone by withDefaults (it is Start, not withDefaults, that translates
// it into ServerOptions.IdleEvict's own zero-means-never spelling).
func TestConfigFeedIdleEvictNegativeMeansNever(t *testing.T) {
	cfg := minimalConfig()
	cfg.FeedIdleEvict = -1

	if err := cfg.withDefaults(); err != nil {
		t.Fatalf("withDefaults: %v", err)
	}

	if cfg.FeedIdleEvict != -1 {
		t.Errorf("FeedIdleEvict = %v, want -1 (untouched)", cfg.FeedIdleEvict)
	}
}

// TestConfigFeedIdleEvictPositiveIsHonoured: an explicit positive value
// passes through withDefaults unchanged.
func TestConfigFeedIdleEvictPositiveIsHonoured(t *testing.T) {
	cfg := minimalConfig()
	cfg.FeedIdleEvict = 30 * time.Second

	if err := cfg.withDefaults(); err != nil {
		t.Fatalf("withDefaults: %v", err)
	}

	if cfg.FeedIdleEvict != 30*time.Second {
		t.Errorf("FeedIdleEvict = %v, want 30s", cfg.FeedIdleEvict)
	}
}
