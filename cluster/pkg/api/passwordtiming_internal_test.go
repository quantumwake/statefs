package api

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// fixedPasswords is the smallest IdentityStore for verifyPassword: one
// known username.
type fixedPasswords struct {
	IdentityStore
	hash string
}

func (f fixedPasswords) PasswordOf(_ context.Context, username string) (string, postgres.Identity, string, bool, error) {
	if username != "alice" {
		return "", postgres.Identity{}, "", false, nil
	}

	return f.hash, postgres.Identity{Username: "alice"}, "cred-1", true, nil
}

// TestUnknownUsernameCostsABcryptCompare pins SR-35: an unknown username
// runs exactly one password compare, like a wrong password does, so the
// response time does not say which usernames exist.
func TestUnknownUsernameCostsABcryptCompare(t *testing.T) {
	compares := 0
	s := &Server{identity: fixedPasswords{hash: "$2a$10$stored"}, checkPassword: func(string, string) bool {
		compares++
		return false
	}}

	if _, _, ok, err := s.verifyPassword(context.Background(), "alice", "wrong"); ok || err != nil {
		t.Fatalf("wrong password: ok=%v err=%v", ok, err)
	}
	wrong := compares

	compares = 0
	if _, _, ok, err := s.verifyPassword(context.Background(), "nobody", "anything"); ok || err != nil {
		t.Fatalf("unknown user: ok=%v err=%v", ok, err)
	}
	if compares != wrong || compares != 1 {
		t.Fatalf("unknown username ran %d compares, a wrong password ran %d; want exactly 1 each (a timing oracle otherwise)", compares, wrong)
	}
}
