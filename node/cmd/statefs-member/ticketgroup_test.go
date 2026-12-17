package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// RFC-0036 §4: a member refuses a ticket for another node group, for reads
// and for writes, and says so with a code that a client can act on.
func TestGateRefusesATicketForAnotherGroup(t *testing.T) {
	pub, priv := mustKeypair(t)
	member := newCapsTestMember(t, newCapsTestEngine(t)) // group "g"
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), member, admission{})

	for _, c := range []struct {
		name, group string
		want        int
	}{
		{"this group", "g", http.StatusOK},
		{"another group", "old", http.StatusMisdirectedRequest},
		{"a ticket from an older directory", "", http.StatusOK},
	} {
		for _, verb := range []string{ticket.VerbRead, ticket.VerbWrite} {
			now := time.Now()
			raw, err := ticket.Mint(priv, ticket.Payload{User: "u1", Sub: "coder", Namespace: "ns", Tenant: "t",
				Verbs: []string{verb}, Exp: now.Add(time.Minute).Unix(), Group: c.group})
			if err != nil {
				t.Fatal(err)
			}

			body := `[{"a":1}]`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/state/ns", strings.NewReader(body))
			if err := ticket.SignRequest(req, raw, []byte(body), now); err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			ok := gate.allow(rec, req, "ns", verb, []byte(body))
			if ok != (c.want == http.StatusOK) || rec.Code != c.want {
				t.Errorf("%s, %s: allowed = %v, status = %d, want %d", c.name, verb, ok, rec.Code, c.want)
			}

			if c.want == http.StatusOK {
				continue
			}

			var answer struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || answer.Code != ticket.CodeWrongGroup {
				t.Errorf("%s, %s: answer = %s", c.name, verb, rec.Body)
			}
		}
	}
}
