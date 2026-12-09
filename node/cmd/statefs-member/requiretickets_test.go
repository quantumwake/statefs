package main

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// With MEMBER_REQUIRE_TICKETS the member refuses to start on a directory
// that advertises no key; without it, the open default holds.
func TestRequireTickets(t *testing.T) {
	if err := requireTickets(nil, true); err == nil {
		t.Fatal("an open data plane was allowed under MEMBER_REQUIRE_TICKETS")
	}
	if err := requireTickets(nil, false); err != nil {
		t.Fatalf("the open default was refused: %v", err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if err := requireTickets(ticket.NewVerifier(pub, 30*time.Second), true); err != nil {
		t.Fatalf("a verifier was refused: %v", err)
	}
}

// A value that does not parse fails startup rather than run open.
func TestTicketsRequiredParses(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true, "TRUE": true} {
		got, err := ticketsRequired(raw)
		if err != nil || got != want {
			t.Errorf("ticketsRequired(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"yes", "ture", "on"} {
		if _, err := ticketsRequired(raw); err == nil {
			t.Errorf("ticketsRequired(%q) parsed; want an error", raw)
		}
	}
}
