package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// kindAnswer is the 403 body of a refused kind.
type kindAnswer struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	Row   int    `json:"row"`
	Kind  string `json:"kind"`
}

// signedAppend builds an append request with a real signed write ticket
// that carries the given kinds (nil = no limit), and the gate that
// verifies it.
func signedAppend(t *testing.T, ns, body string, kinds []string) (*http.Request, ticketGate) {
	t.Helper()
	pub, priv := mustKeypair(t)
	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{User: "u1", Sub: "coder", Namespace: ns, Tenant: "t",
		Verbs: []string{ticket.VerbWrite}, Exp: now.Add(time.Minute).Unix(), Kinds: kinds})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/"+ns, strings.NewReader(body))
	if err := ticket.SignRequest(req, raw, []byte(body), now); err != nil {
		t.Fatalf("sign: %v", err)
	}

	return req, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{})
}

// The check of RFC-0035 §4.3, through the route's own pre-append step and
// with a real signed ticket.
func TestPrepareAppendChecksTheKinds(t *testing.T) {
	list := []string{"post.comment", "post.claim"}
	long := strings.Repeat("é", 1000)
	cases := []struct {
		name  string
		kinds []string
		body  string
		// refused: the row and the kind that the answer must name.
		refused  bool
		row      int
		wantKind string
	}{
		{"no rules: a row with no kind", nil, `[{"text":"x"}]`, false, 0, ""},
		{"no rules: any kind", nil, `[{"kind":"post.decision"},{"kind":7},{"Kind":"x"}]`, false, 0, ""},
		{"an allowed kind", list, `[{"kind":"post.comment"}]`, false, 0, ""},
		{"a batch of allowed kinds", list, `[{"kind":"post.comment"},{"kind":"post.claim"}]`, false, 0, ""},
		{"an empty batch", list, `[]`, false, 0, ""},
		{"an empty list refuses each kind", []string{}, `[{"kind":"post.comment"}]`, true, 0, "post.comment"},
		{"an empty list refuses a row with no kind", []string{}, `[{"text":"x"}]`, true, 0, ""},
		{"a kind that is not in the list", list, `[{"kind":"post.decision"}]`, true, 0, "post.decision"},
		{"no kind", list, `[{"text":"x"}]`, true, 0, ""},
		{"an empty kind", list, `[{"kind":""}]`, true, 0, ""},
		{"a null row", list, `[null]`, true, 0, ""},
		{"a kind that is null", list, `[{"kind":null}]`, true, 0, ""},
		{"a kind that is a number", list, `[{"kind":7}]`, true, 0, ""},
		{"a kind that is a list", list, `[{"kind":["post.comment"]}]`, true, 0, ""},
		{"a kind that is not at the top level", list, `[{"data":{"kind":"post.comment"}}]`, true, 0, ""},
		{"another letter case", list, `[{"kind":"Post.Comment"}]`, true, 0, "Post.Comment"},
		{"a space after the kind", list, `[{"kind":"post.comment "}]`, true, 0, "post.comment "},
		{"the start of an allowed kind", list, `[{"kind":"post"}]`, true, 0, "post"},
		{"two kinds: the last one is stored, so the last one counts", list, `[{"kind":"post.comment","kind":"post.decision"}]`, true, 0, "post.decision"},
		{"a second field Kind", list, `[{"kind":"post.comment","Kind":"post.decision"}]`, true, 0, ""},
		// Go's JSON decoder also matches the Kelvin sign (U+212A) with k.
		{"a second field with a Kelvin sign", list, `[{"kind":"post.comment","Kind":"post.decision"}]`, true, 0, ""},
		{"one refused row in a batch", list, `[{"kind":"post.comment"},{"kind":"post.claim"},{"kind":"post.decision"}]`, true, 2, "post.decision"},
		{"a very long kind is cut", list, `[{"kind":"` + long + `"}]`, true, 0, strings.Repeat("é", 32) + "..."},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, gate := signedAppend(t, "kinds-ns", tc.body, tc.kinds)
			w := httptest.NewRecorder()
			records, _, ok := prepareAppend(w, req, newCapsTestMember(t, newCapsTestEngine(t)), gate, defaultTestCaps(), "kinds-ns")
			if !tc.refused {
				if !ok {
					t.Fatalf("refused: %d %s", w.Code, w.Body.String())
				}

				return
			}

			if ok || records != nil {
				t.Fatalf("accepted %v, want a refusal", records)
			}

			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
			}

			if w.Body.Len() > 1024 {
				t.Fatalf("the answer has %d bytes, want a short answer", w.Body.Len())
			}

			var out kindAnswer
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode %s: %v", w.Body.String(), err)
			}

			if out.Code != "kind_not_allowed" || out.Row != tc.row || out.Kind != tc.wantKind {
				t.Fatalf("answer = %+v, want kind_not_allowed, row %d, kind %q", out, tc.row, tc.wantKind)
			}
		})
	}
}

// A member with tickets off verifies no ticket, so it checks no kinds.
func TestPrepareAppendWithTicketsOffChecksNoKinds(t *testing.T) {
	body := []byte(`[{"text":"x"},{"kind":"post.decision"}]`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/open-ns", bytes.NewReader(body))
	w := httptest.NewRecorder()
	if _, _, ok := prepareAppend(w, req, newCapsTestMember(t, newCapsTestEngine(t)), newTicketGate(nil, nil, admission{}), defaultTestCaps(), "open-ns"); !ok {
		t.Fatalf("refused: %d %s", w.Code, w.Body.String())
	}
}

// Through the real route: one refused row refuses the full append, and the
// engine stores no row of it.
func TestAppendRouteStoresNothingWhenOneKindIsRefused(t *testing.T) {
	const ns = "kinds-route-ns"
	eng := newCapsTestEngine(t)
	body := `[{"kind":"post.comment"},{"kind":"post.decision"}]`
	req, gate := signedAppend(t, ns, body, []string{"post.comment"})
	mux := http.NewServeMux()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, gate, defaultTestCaps(), &node.ReadMeter{})

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
	}

	got, err := eng.Read(context.Background(), ns, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if got.TotalRows != 0 || len(got.Records) != 0 {
		t.Fatalf("the engine stored %d rows, want none", got.TotalRows)
	}
}

// statefs/client keeps 256 bytes of an error body. The code must be in
// them, also for the longest kind.
func TestKindRefusalStartsWithTheCode(t *testing.T) {
	w := httptest.NewRecorder()
	long := strings.Repeat("k", 10*maxKindInAnswer)
	writeKindRefusal(w, refuseKinds([]types.Record{{"kind": long}}, ticket.Payload{Kinds: []string{}}))
	if body := w.Body.String(); !strings.HasPrefix(body, `{"code":"kind_not_allowed"`) {
		t.Fatalf("the answer does not start with the code: %.80s", body)
	}
}
