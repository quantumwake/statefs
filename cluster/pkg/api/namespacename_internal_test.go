package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/clustercred"
)

// SR-39: the name allowlist, every shape a client mints on the good side
// and every character that rewrites a URL, a path or a glob on the bad.
func TestValidateNamespaceNameAllowlist(t *testing.T) {
	for _, ok := range []string{"users", "0f6d9a2e-1b3c-4d5e-8f90-abcdef123456", "tenant.ns", "a.b.c", "seat:2", "app@acme", "_x-y_", strings.Repeat("a", maxNamespaceNameBytes)} {
		if err := validateNamespaceName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}

	for _, bad := range []string{"", ".", "..", "victim-ns#x", "a?b", "a/b", "a\\b", "a%23b", "*", "a[b", "with space", "über", "x\x00y", "tab\there", "a;b", "a&b", strings.Repeat("a", maxNamespaceNameBytes+1)} {
		if err := validateNamespaceName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// SR-39, the second wall: a name that reaches a member admin URL is one
// escaped path segment, whatever it holds.
func TestMemberAdminURLEscapesTheNamespace(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
	}))
	t.Cleanup(member.Close)

	cred := clustercred.NewStatic("op-token")
	ctx := context.Background()
	if err := deleteOnMember(ctx, member.URL+"/", "victim#x", cred); err != nil {
		t.Fatal(err)
	}
	if err := cordonOnMember(ctx, member.URL, "victim?x", true, cred); err != nil {
		t.Fatal(err)
	}
	if err := postJSON(ctx, memberAdminURL(member.URL, "durability", "a/b"), map[string]string{"mode": "sync"}, cred); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"DELETE /admin/namespace/victim%23x",
		"POST /admin/cordon/victim%3Fx",
		"POST /admin/durability/a%2Fb",
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("member saw:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

// The rule: a client-chosen id passes only
// if the server could have minted it — a UUID, or long and random.
func TestValidateNamespaceIDEntropy(t *testing.T) {
	for _, ok := range []string{
		"0f6d9a2e-1b3c-4d5e-8f90-abcdef123456", // UUID4, the server's shape
		"0F6D9A2E-1B3C-1D5E-8F90-ABCDEF123456", // upper-case, another version
		"kQ7pX2mN9vB4cR8tW1yZ3a",               // 22 base62
		"a8f3k2m9q4x7z1c5v6b0n2p4",             // 24 mixed
		"0f6d9a2e-1b3c-4d5e-8f90-abcdef12345",  // not a UUID, but long and random: fine
	} {
		if err := validateNamespaceIDEntropy(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}

	for _, bad := range []string{
		"users", "tenant.ns", "tail-verify", "alice-ns1", "run-20260925-alice-ns1",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", // long, no entropy
		"abababababababababababababab",   // long, two symbols
	} {
		if err := validateNamespaceIDEntropy(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
