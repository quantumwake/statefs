package main

// index_idle_close_test.go exercises INDEX_IDLE_CLOSE's env-parsing
// function: what each spelling resolves to, and that a bad value warns
// and takes the default rather than killing the member — copied in shape
// from feed_idle_evict_test.go, the rule every tunable in main.go follows
// (see indexIdleClose's own doc comment and RFC-0022 §6.3). The one
// difference: indexIdleClose logs an INFO line on every branch, not just
// "off" and invalid, since nothing else echoes this knob's effective
// value at startup — feedIdleEvict's tests only check for a WARN line, so
// this file checks for the INFO line the other branches produce too.

import (
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
)

func TestIndexIdleCloseEmptyTakesTheEngineDefault(t *testing.T) {
	logger, buf := captureLogger()

	if got := indexIdleClose(logger, ""); got != 0 {
		t.Errorf("empty = %v, want 0 (unset — engine.Config resolves the default)", got)
	}

	if !strings.Contains(buf.String(), "level=INFO") {
		t.Errorf("empty should still log at INFO what the effective default is:\n%s", buf.String())
	}
}

// TestIndexIdleCloseDisablingSpellings: every way of saying "never close"
// lands on a negative duration, which is how engine.Config carries it
// (zero there already means "unset").
func TestIndexIdleCloseDisablingSpellings(t *testing.T) {
	for _, raw := range []string{"off", "0", "0s", "-1s"} {
		logger, _ := captureLogger()

		if got := indexIdleClose(logger, raw); got >= 0 {
			t.Errorf("%q = %v, want a negative duration (never close)", raw, got)
		}
	}
}

func TestIndexIdleCloseParsesAGoDuration(t *testing.T) {
	logger, _ := captureLogger()

	if got := indexIdleClose(logger, "30s"); got != 30*time.Second {
		t.Errorf("30s = %v, want 30s", got)
	}

	if got := indexIdleClose(logger, "5m"); got != 5*time.Minute {
		t.Errorf("5m = %v, want 5m", got)
	}
}

// TestIndexIdleCloseInvalidDurationWarnsAndDefaults is the rule this knob
// shares with every other tunable main.go resolves: an operator's typo
// must not stop a member coming up. It resolves to the "unset" zero (so
// engine.Config resolves engine.DefaultIndexIdleClose) and warns once,
// naming both the rejected value and the default that replaced it.
func TestIndexIdleCloseInvalidDurationWarnsAndDefaults(t *testing.T) {
	logger, buf := captureLogger()

	if got := indexIdleClose(logger, "not-a-duration"); got != 0 {
		t.Fatalf("invalid = %v, want 0 (unset — the engine default applies)", got)
	}

	out := buf.String()
	if strings.Count(out, "level=WARN") != 1 {
		t.Fatalf("want exactly one WARN line, got:\n%s", out)
	}

	for _, want := range []string{"not-a-duration", engine.DefaultIndexIdleClose.String()} {
		if !strings.Contains(out, want) {
			t.Errorf("warning does not name %q:\n%s", want, out)
		}
	}
}
