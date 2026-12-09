package main

// feed_idle_evict_test.go exercises FEED_IDLE_EVICT's env-parsing
// function: what each spelling resolves to, and that a bad value warns
// and takes the default rather than killing the member — the rule every
// other tunable in main.go already follows (see feedIdleEvict's own doc
// comment and RFC-0022 §6.3).

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
)

// captureLogger answers a logger and the buffer it writes to, so a test
// can assert on what an operator would actually read.
func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func TestFeedIdleEvictEmptyTakesTheNodeDefault(t *testing.T) {
	logger, _ := captureLogger()

	if got := feedIdleEvict(logger, ""); got != 0 {
		t.Errorf("empty = %v, want 0 (unset — node.Config.withDefaults applies the default)", got)
	}
}

// TestFeedIdleEvictDisablingSpellings: every way of saying "never evict"
// lands on a negative duration, which is how node.Config carries it (zero
// there already means "unset").
func TestFeedIdleEvictDisablingSpellings(t *testing.T) {
	for _, raw := range []string{"off", "0", "0s", "-1s"} {
		logger, _ := captureLogger()

		if got := feedIdleEvict(logger, raw); got >= 0 {
			t.Errorf("%q = %v, want a negative duration (never evict)", raw, got)
		}
	}
}

func TestFeedIdleEvictParsesAGoDuration(t *testing.T) {
	logger, _ := captureLogger()

	if got := feedIdleEvict(logger, "30s"); got != 30*time.Second {
		t.Errorf("30s = %v, want 30s", got)
	}

	if got := feedIdleEvict(logger, "5m"); got != 5*time.Minute {
		t.Errorf("5m = %v, want 5m", got)
	}
}

// TestFeedIdleEvictInvalidDurationWarnsAndDefaults is the rule this knob
// shares with every other tunable main.go resolves: an operator's typo
// must not stop a member coming up. It resolves to the "unset" zero (so
// node.Config.withDefaults applies DefaultFeedIdleEvict) and warns once,
// naming both the rejected value and the default that replaced it.
func TestFeedIdleEvictInvalidDurationWarnsAndDefaults(t *testing.T) {
	logger, buf := captureLogger()

	if got := feedIdleEvict(logger, "not-a-duration"); got != 0 {
		t.Fatalf("invalid = %v, want 0 (unset — the node default applies)", got)
	}

	out := buf.String()
	if strings.Count(out, "level=WARN") != 1 {
		t.Fatalf("want exactly one WARN line, got:\n%s", out)
	}

	for _, want := range []string{"not-a-duration", node.DefaultFeedIdleEvict.String()} {
		if !strings.Contains(out, want) {
			t.Errorf("warning does not name %q:\n%s", want, out)
		}
	}
}
