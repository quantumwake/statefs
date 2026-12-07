package oidcauth

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStoreIsPrivateAndAtomic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}

	f := newFakeIdP(t)
	c, _, _ := newTestClient(t, f, f.config(FlowPKCELoopback))
	signIn(t, c)

	info, err := os.Stat(c.store.path())
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("tokens/oidc.json mode = %04o, want 0600", perm)
	}

	dirInfo, err := os.Stat(c.store.dir)
	if err != nil {
		t.Fatal(err)
	}

	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("tokens/ mode = %04o, want 0700", perm)
	}

	entries, _ := os.ReadDir(c.store.dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".oidc-") {
			t.Fatalf("a temp file was left behind: %s", e.Name())
		}
	}

	raw, _ := os.ReadFile(c.store.path())
	for _, field := range []string{`"refresh_token"`, `"id_token"`, `"exp"`, `"issuer"`, `"client_id"`, `"sub"`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("the store lacks %s", field)
		}
	}
}

func TestStoreRefusesLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}

	s := newStore(t.TempDir())
	if err := s.save(tokens{Issuer: "https://idp.example", ClientID: "c", IDToken: "x.y.z"}); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(s.path(), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := s.load(); err == nil || !strings.Contains(err.Error(), "readable by other users") {
		t.Fatalf("load of a 0644 store: %v", err)
	}
}

func TestStoreCorruptIsNotATokenLeak(t *testing.T) {
	s := newStore(t.TempDir())
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(s.dir, "oidc.json"), []byte(`{"id_token":"secret-ish`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := s.load()
	if err == nil || strings.Contains(err.Error(), "secret-ish") {
		t.Fatalf("corrupt store: %v", err)
	}
}
