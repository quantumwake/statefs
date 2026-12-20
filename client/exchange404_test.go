package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// keyClient is a client with an API key. Its directory answers the first
// exchange with status and body, and each one after it with a token.
func keyClient(t *testing.T, status int, body string) (*Client, *int) {
	t.Helper()
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		if asked == 1 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"token": "acting", "expires_in": 900})
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "", srv.Client())
	c.Credentials = Credentials{APIKey: "sk_key"}
	return c, &asked
}

// One 404 at the exchange fails that call. The key must not become the bearer
// for the life of the process: a directory that has the exchange refuses it.
func TestOneMissingExchangeFailsOnlyThatCall(t *testing.T) {
	for name, a := range map[string]struct {
		status int
		body   string
	}{
		"not found":         {http.StatusNotFound, `{"error":"not found"}`},
		"a page":            {http.StatusNotFound, "<html>404 Not Found</html>"},
		"empty":             {http.StatusNotFound, ""},
		"identity is off":   {http.StatusServiceUnavailable, `{"error":"identity not enabled"}`},
		"the text, not 404": {http.StatusBadGateway, "404 page not found"},
	} {
		t.Run(name, func(t *testing.T) {
			c, asked := keyClient(t, a.status, a.body)
			if got, err := c.bearer(t.Context()); err == nil || got != "" || !strings.Contains(err.Error(), "token exchange: HTTP ") {
				t.Errorf("the first call: %q, %v", got, err)
			}

			for range 2 {
				if got, err := c.bearer(t.Context()); err != nil || got != "acting" {
					t.Errorf("after it: %q, %v", got, err)
				}
			}

			if *asked != 2 {
				t.Errorf("asked %d times", *asked)
			}
		})
	}
}

// A directory older than the exchange has no such route, and takes the key as
// the bearer. That is for one call: the next one asks again.
func TestNoExchangeRouteSendsTheKeyForOneCall(t *testing.T) {
	c, _ := keyClient(t, http.StatusNotFound, "404 page not found\n")
	for _, want := range []string{"sk_key", "acting", "acting"} {
		if got, err := c.bearer(t.Context()); err != nil || got != want {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}
}
