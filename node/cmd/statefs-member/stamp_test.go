package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// A client cannot name its own writer: whatever it sends under _by or _act
// is replaced by the verified subject, and _act appears only for act_as.
func TestStampWriterReplacesWhatTheClientSent(t *testing.T) {
	recs := []types.Record{
		{"text": "approve", "_by": "someone-else", "_act": "forged-app"},
		{"text": "plain"},
	}
	stampWriter(recs, ticket.Payload{Sub: "reviewer"})
	for i, r := range recs {
		if r["_by"] != "reviewer" {
			t.Fatalf("record %d _by = %v, want the verified subject", i, r["_by"])
		}
		if _, ok := r["_act"]; ok {
			t.Fatalf("record %d kept an _act with no act_as on the ticket: %v", i, r["_act"])
		}
	}

	recs = []types.Record{{"text": "x"}}
	stampWriter(recs, ticket.Payload{Sub: "alice", Act: "acme-app"})
	if recs[0]["_by"] != "alice" || recs[0]["_act"] != "acme-app" {
		t.Fatalf("act_as stamp = %v", recs[0])
	}
}

// Tickets off verifies no one: the client's values are removed and nothing
// is stamped, so the row reads as unproven.
func TestStampWriterWithTicketsOffStampsNothing(t *testing.T) {
	recs := []types.Record{{"text": "x", "_by": "admin", "_act": "app"}}
	stampWriter(recs, ticket.Payload{})
	if _, ok := recs[0]["_by"]; ok {
		t.Fatalf("an open rig kept a client _by: %v", recs[0])
	}
	if _, ok := recs[0]["_act"]; ok {
		t.Fatalf("an open rig kept a client _act: %v", recs[0])
	}
}

// Through the route's own pre-append step, with a real signed ticket: an
// append signed as "reviewer" that claims _by "someone-else" reaches the
// engine as reviewer. (The engine write itself needs a settled leader,
// which the kind drills cover; this pins that the verified subject, not
// the body, is what is stamped.)
func TestPrepareAppendStampsTheVerifiedSubject(t *testing.T) {
	pub, priv := mustKeypair(t)
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{})

	body := []byte(`[{"kind":"post.assessment","mark":"verified","_by":"someone-else","_act":"forged"}]`)
	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{User: "u1", Sub: "reviewer", Namespace: "stamp-ns", Tenant: "t",
		Verbs: []string{ticket.VerbWrite}, Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/stamp-ns", bytes.NewReader(body))
	if err := ticket.SignRequest(req, raw, body, now); err != nil {
		t.Fatalf("sign: %v", err)
	}

	w := httptest.NewRecorder()
	records, _, ok := prepareAppend(w, req, newCapsTestMember(t, newCapsTestEngine(t)), gate, defaultTestCaps(), "stamp-ns")
	if !ok {
		t.Fatalf("refused: %d %s", w.Code, w.Body.String())
	}
	if len(records) != 1 || records[0]["_by"] != "reviewer" {
		t.Fatalf("records = %v, want _by reviewer", records)
	}
	if _, ok := records[0]["_act"]; ok {
		t.Fatalf("a forged _act survived: %v", records[0])
	}
}

// With tickets off, the same step removes the client's writer fields and
// stamps nothing.
func TestPrepareAppendWithTicketsOffStampsNothing(t *testing.T) {
	body := []byte(`[{"text":"x","_by":"admin"}]`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/open-ns", bytes.NewReader(body))
	w := httptest.NewRecorder()
	records, _, ok := prepareAppend(w, req, newCapsTestMember(t, newCapsTestEngine(t)), newTicketGate(nil, nil, admission{}), defaultTestCaps(), "open-ns")
	if !ok {
		t.Fatalf("refused: %d %s", w.Code, w.Body.String())
	}
	if _, has := records[0]["_by"]; has {
		t.Fatalf("an open rig kept a client _by: %v", records[0])
	}
}
