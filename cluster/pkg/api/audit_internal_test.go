package api

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// callerName names the application that acts for a seat (act_as).
func TestCallerNameNamesTheActingApplication(t *testing.T) {
	cases := map[string]auth.Identity{
		"operator":                 {},
		"ana":                      {Username: "ana"},
		"ana (application portal)": {Username: "ana", Actor: "portal"},
	}
	for want, id := range cases {
		if got := callerName(id); got != want {
			t.Fatalf("callerName(%+v) = %q, want %q", id, got, want)
		}
	}
}

// A caller with no credential that names anybody (dev mode, no bearer)
// is unknown, never the operator.
func TestChangedByUnknownCaller(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	got := s.changedBy(httptest.NewRequest("POST", "/", nil), changer{tenant: "acme"})
	want := map[string]string{"caller_kind": "unknown", "by": "unknown", "credential_kind": "none", "tenant": "acme"}
	for i := 0; i+1 < len(got); i += 2 {
		k, _ := got[i].(string)
		v, _ := got[i+1].(string)
		if w, ok := want[k]; ok && v != w {
			t.Fatalf("%s = %q, want %q", k, v, w)
		}
	}
}

// credOnly answers TokenCredential; nothing else is called here.
type credOnly struct{ IdentityStore }

func (credOnly) TokenCredential(context.Context, string) (string, string, bool, error) {
	return "public_key", "auth-1", true, nil
}

// An act_as token: the line names the seat and the application acting for
// it, with the application's credential.
func TestChangedByActAs(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil)), identity: credOnly{}}
	id := auth.Identity{Username: "ana", MembershipID: "m-ana", Actor: "portal"}
	got := s.changedBy(httptest.NewRequest("POST", "/", nil), changer{id: id, tenant: "acme"})
	want := map[string]string{"caller_kind": "seat", "by": "ana (application portal)", "by_seat": "m-ana", "credential_kind": "public_key", "credential_id": "auth-1"}
	seen := map[string]bool{}
	for i := 0; i+1 < len(got); i += 2 {
		k, _ := got[i].(string)
		v, _ := got[i+1].(string)
		if w, ok := want[k]; ok {
			seen[k] = true
			if v != w {
				t.Fatalf("%s = %q, want %q", k, v, w)
			}
		}
	}

	if len(seen) != len(want) {
		t.Fatalf("fields %v, want all of %v", got, want)
	}
}
