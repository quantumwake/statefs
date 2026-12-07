package verbs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// guarded answers a client whose transport is the HTML guard, and a
// server that answers with handler.
func guarded(t *testing.T, handler http.HandlerFunc) (*http.Client, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &http.Client{Transport: htmlGuard{}}, srv.URL
}

func get(t *testing.T, hc *http.Client, url string) (*http.Response, string, error) {
	t.Helper()
	resp, err := hc.Get(url)
	if err != nil {
		return nil, "", err
	}

	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp, string(b), nil
}

func TestHTMLGuardReplacesAnErrorPage(t *testing.T) {
	hc, url := guarded(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		io.WriteString(w, nginx413)
	})

	resp, body, err := get(t, hc, url+"/api/v1/state/ns-1?x=secret")
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d; the guard must keep it", resp.StatusCode)
	}

	host := strings.TrimPrefix(url, "http://")
	want := `an HTML page ("413 Request Entity Too Large") from ` + host + `/api/v1/state/ns-1, not a statefs answer; a proxy in front of statefs refused the request as too large (for load, lower --batch)`
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}

	if strings.Contains(body, "secret") {
		t.Fatal("the query string reached the message")
	}
}

func TestHTMLGuardSniffsAnUntypedErrorPage(t *testing.T) {
	hc, url := guarded(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Content-Type"] = nil // no sniffing by net/http either
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, "\n<!DOCTYPE html><html><head><title>502\n  Bad   Gateway</title></head><body>x</body></html>")
	})

	resp, body, err := get(t, hc, url+"/api/v1/cluster/route/ns-1")
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusBadGateway || strings.Contains(body, "<") {
		t.Fatalf("status %d, body %q", resp.StatusCode, body)
	}

	if !strings.Contains(body, `("502 Bad Gateway")`) || !strings.Contains(body, "may be down or restarting") {
		t.Fatalf("body = %q", body)
	}
}

func TestHTMLGuardFailsAnHTMLSuccess(t *testing.T) {
	// A web console at the directory URL: 200 and its index page.
	hc, url := guarded(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<!doctype html><html><head><title>console</title></head><body></body></html>")
	})

	_, _, err := get(t, hc, url+"/api/v1/cluster/route/ns-1")
	if err == nil {
		t.Fatal("an HTML 200 passed as an answer")
	}

	if msg := err.Error(); strings.Contains(msg, "<") || !strings.Contains(msg, "HTTP 200") || !strings.Contains(msg, "check the directory URL") {
		t.Fatalf("error = %q", msg)
	}
}

func TestHTMLGuardLeavesOtherAnswersAlone(t *testing.T) {
	cases := []struct {
		name, ct, body string
		status         int
	}{
		{"json error", "application/json", `{"error":"nope","code":"append_too_large"}`, http.StatusRequestEntityTooLarge},
		{"untyped text error", "", "upstream connect error or disconnect/reset before headers", http.StatusServiceUnavailable},
		{"json success", "application/json", `{"row_count":3}`, http.StatusOK},
		{"event stream", "text/event-stream", "data: {}\n\n", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hc, url := guarded(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.ct == "" {
					w.Header()["Content-Type"] = nil
				} else {
					w.Header().Set("Content-Type", tc.ct)
				}

				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})

			resp, body, err := get(t, hc, url)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tc.status || body != tc.body {
				t.Fatalf("status %d body %q; want %d %q", resp.StatusCode, body, tc.status, tc.body)
			}
		})
	}
}

// TestClientTimeoutCarriesTheGuard: every verb's client goes through
// ClientTimeout, so an SDK error built from the body is plain text.
func TestClientTimeoutCarriesTheGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "<html><head><title>404 Not Found</title></head><body><h1>Not Found</h1></body></html>")
	}))
	defer srv.Close()

	old := Conn
	defer func() { Conn = old }()
	Conn.Directory, Conn.Ingress, Conn.Token, Conn.BasicAuth = srv.URL, "", "", nil

	_, err := Client().Route(context.Background(), "ns-1")
	if err == nil {
		t.Fatal("route succeeded on a 404 page")
	}

	msg := err.Error()
	if strings.Contains(msg, "<") || !strings.Contains(msg, "HTTP 404") || !strings.Contains(msg, `"404 Not Found"`) {
		t.Fatalf("error = %q", msg)
	}
}
