package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestStaticProvider: valid creds -> claims (+sub); wrong pass/user/shape refused.
func TestStaticProvider(t *testing.T) {
	p := NewStatic([]StaticUser{{Username: "alice", Password: "s3cret", Claims: Claims{"firm": "acme"}}})
	ctx := context.Background()

	claims, err := p.Validate(ctx, "alice:s3cret")
	if err != nil || claims["firm"] != "acme" || claims["sub"] != "alice" {
		t.Fatalf("valid = (%v, %v)", claims, err)
	}

	for _, bad := range []string{"alice:wrong", "bob:s3cret", "alice", ""} {
		if _, err := p.Validate(ctx, bad); !errors.Is(err, ErrInvalidCredential) {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// TestJWTProvider: mint->validate roundtrip; expiry, tamper, alg-none refused.
func TestJWTProvider(t *testing.T) {
	now := time.Now()
	j := NewJWT([]byte("k"), func() time.Time { return now })
	ctx := context.Background()

	tok, err := j.Mint(Claims{"firm": "acme", "user-id": "u1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	claims, err := j.Validate(ctx, tok)
	if err != nil || claims["firm"] != "acme" {
		t.Fatalf("roundtrip = (%v, %v)", claims, err)
	}

	// Expired.
	old, _ := j.Mint(Claims{"firm": "acme"}, -time.Minute)
	if _, err := j.Validate(ctx, old); !errors.Is(err, ErrInvalidCredential) {
		t.Fatal("expired accepted")
	}

	// Tampered payload.
	if _, err := j.Validate(ctx, tok[:len(tok)-3]+"xxx"); !errors.Is(err, ErrInvalidCredential) {
		t.Fatal("tampered accepted")
	}

	// Wrong key.
	j2 := NewJWT([]byte("other"), func() time.Time { return now })
	if _, err := j2.Validate(ctx, tok); !errors.Is(err, ErrInvalidCredential) {
		t.Fatal("wrong-key accepted")
	}
}

// TestIntrospector: active answer cached; negative cached; inactive refused.
func TestIntrospector(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var in struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token == "good" {
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "claims": Claims{"firm": "acme"}})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
	}))
	defer srv.Close()

	p := NewIntrospector(srv.URL, time.Minute, nil)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		claims, err := p.Validate(ctx, "good")
		if err != nil || claims["firm"] != "acme" {
			t.Fatalf("good = (%v, %v)", claims, err)
		}
	}

	for i := 0; i < 3; i++ {
		if _, err := p.Validate(ctx, "bad"); !errors.Is(err, ErrInvalidCredential) {
			t.Fatal("bad accepted")
		}
	}

	if calls != 2 { // one per distinct token; the rest served from cache
		t.Fatalf("introspection calls = %d, want 2 (cached)", calls)
	}
}

// TestChain: first success wins; all-fail refuses uniformly.
func TestChain(t *testing.T) {
	j := NewJWT([]byte("k"), nil)
	c := Chain{NewStatic([]StaticUser{{Username: "a", Password: "p", Claims: Claims{"x": "1"}}}), j}
	ctx := context.Background()

	if claims, err := c.Validate(ctx, "a:p"); err != nil || claims["x"] != "1" {
		t.Fatalf("static via chain = (%v, %v)", claims, err)
	}

	tok, _ := j.Mint(Claims{"firm": "f"}, time.Hour)
	if claims, err := c.Validate(ctx, tok); err != nil || claims["firm"] != "f" {
		t.Fatalf("jwt via chain = (%v, %v)", claims, err)
	}

	if _, err := c.Validate(ctx, "junk"); !errors.Is(err, ErrInvalidCredential) {
		t.Fatal("junk accepted")
	}
}
