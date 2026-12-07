package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// §6.3.1 condition 3: the proxy fetches the verify key as a member does and
// refuses to start on a 404 — no open mode — while a key is a verifier.
func TestTheProxyRefusesToStartWithoutAVerifyKey(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer none.Close()
	if _, err := fetchVerifier(context.Background(), none.URL, logger); !errors.Is(err, ErrNoVerifyKey) {
		t.Fatalf("404 from the directory: %v, want ErrNoVerifyKey", err)
	}

	pub, _, _ := ed25519.GenerateKey(nil)
	some := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"alg":"ed25519","public_key":%q}`, base64.StdEncoding.EncodeToString(pub))
	}))
	defer some.Close()
	v, err := fetchVerifier(context.Background(), some.URL, logger)
	if err != nil || v == nil {
		t.Fatalf("a key: verifier=%v err=%v", v, err)
	}
}

// PROXY_ROUTE_CACHE_MAX bounds the resolver's memory however many
// namespaces pass through: past the bound the soonest-expiring entry goes.
func TestTheRouteCacheIsBounded(t *testing.T) {
	r := &resolver{max: 2, routes: map[string]string{}, until: map[string]time.Time{}}
	r.remember("a", "http://m1")
	r.remember("b", "http://m2")
	r.remember("c", "http://m3")
	if r.size() != 2 {
		t.Fatalf("cache holds %d entries past a bound of 2", r.size())
	}
	if _, ok := r.routes["a"]; ok {
		t.Fatal("the oldest entry survived the bound")
	}
	r.remember("b", "http://m2") // refreshing a known entry needs no eviction
	if r.size() != 2 {
		t.Fatalf("refresh changed the size to %d", r.size())
	}
	for i := 0; i < 1000; i++ {
		r.remember(fmt.Sprintf("ns-%d", i), "http://m")
	}
	if r.size() != 2 {
		t.Fatalf("1000 namespaces later the cache holds %d", r.size())
	}
}
