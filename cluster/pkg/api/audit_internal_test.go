package api

import (
	"context"
	"errors"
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

// liveCred answers TokenCredential only on a live context.
type liveCred struct{ IdentityStore }

func (liveCred) TokenCredential(ctx context.Context, _ string) (string, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", "", false, err
	}

	if _, ok := ctx.Deadline(); !ok {
		return "", "", false, errors.New("no deadline on the read")
	}

	return "password", "auth-2", true, nil
}

// A client that hangs up after the change does not cost the line its
// credential, and the read has a deadline.
func TestChangedBySurvivesAHangUp(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil)), identity: liveCred{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("POST", "/", nil).WithContext(ctx)
	got := s.changedBy(r, changer{id: auth.Identity{Username: "ana", MembershipID: "m-ana"}, tenant: "acme"})
	for i := 0; i+1 < len(got); i += 2 {
		if got[i] == "credential_id" && got[i+1] != "auth-2" {
			t.Fatalf("credential_id %v after a hang-up", got[i+1])
		}
	}
}

// A signed bearer that names no seat: by its sub, the credential unknown.
func TestChangedByBareBearer(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	got := s.changedBy(httptest.NewRequest("POST", "/", nil), changer{sub: "breakglass", operator: true, tenant: "acme"})
	want := map[string]string{"caller_kind": "bearer", "by": "breakglass", "credential_kind": "unknown", "authorized_by": "cluster_token"}
	seen := 0
	for i := 0; i+1 < len(got); i += 2 {
		k, _ := got[i].(string)
		if w, ok := want[k]; ok {
			seen++
			if got[i+1] != w {
				t.Fatalf("%s = %v, want %s", k, got[i+1], w)
			}
		}
	}

	if seen != len(want) {
		t.Fatalf("fields %v", got)
	}
}

// A token with a seat but no sub is a seat: the membership decides, never
// the name.
func TestChangedBySeatWithoutName(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil)), identity: credOnly{}}
	got := s.changedBy(httptest.NewRequest("POST", "/", nil), changer{id: auth.Identity{MembershipID: "m-x"}, tenant: "acme"})
	if got[0] != "caller_kind" || got[1] != "seat" {
		t.Fatalf("a seat with no name: %v", got)
	}
}
