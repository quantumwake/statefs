package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ticketRig is a directory and a member in one. The ticket route answers
// status and body for the namespace "gone", and a ticket for any other. The
// member refuses a request with no ticket, when it needs one.
type ticketRig struct {
	status int
	body   string
	open   bool // the member needs no ticket
	asked  int  // calls of the ticket route
}

func (g *ticketRig) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/auth/ticket" {
		if r.Header.Get("X-Statefs-Ticket") == "" && !g.open {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		_, _ = w.Write([]byte(`{}`))
		return
	}

	g.asked++
	if r.URL.Query().Get("ns") == "gone" {
		w.WriteHeader(g.status)
		_, _ = w.Write([]byte(g.body))
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "e30.AAAA", "exp": time.Now().Add(5 * time.Minute).Unix()})
}

func (g *ticketRig) reader(t *testing.T) func(ns string) error {
	t.Helper()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "", srv.Client())
	c.Bearer = "acting"
	return func(ns string) error {
		var out map[string]any
		return c.getJSONData(t.Context(), srv.URL+"/data/"+ns, ns, &out)
	}
}

// One namespace that is gone must not turn the tickets off for the others:
// each request after it would go out unsigned, and the member would refuse
// them all until the process ends.
func TestOneMissingNamespaceKeepsTheTicketsOfTheOthers(t *testing.T) {
	for name, g := range map[string]*ticketRig{
		"not found":         {status: http.StatusNotFound, body: `{"error":"namespace not pinned"}`},
		"not found, a page": {status: http.StatusNotFound, body: "<html>404 Not Found</html>"},
		"not found, empty":  {status: http.StatusNotFound},
		"refused":           {status: http.StatusForbidden, body: `{"error":"no access to this namespace"}`},
	} {
		t.Run(name, func(t *testing.T) {
			read := g.reader(t)
			if err := read("mine"); err != nil {
				t.Fatal(err)
			}

			err := read("gone")
			if err == nil || !strings.Contains(err.Error(), "ticket gone: HTTP ") || IsNotFound(err) != (g.status == http.StatusNotFound) {
				t.Errorf("the namespace that is gone: %v", err)
			}

			for _, ns := range []string{"mine", "other"} {
				if err := read(ns); err != nil {
					t.Errorf("%s after it: %v", ns, err)
				}
			}
		})
	}
}

// A directory with no ticket route: the request goes out unsigned, and the
// answer is not remembered, so one wrong turn locks nothing out.
func TestNoTicketRouteIsNotRemembered(t *testing.T) {
	g := &ticketRig{status: http.StatusNotFound, body: "404 page not found\n", open: true}
	read := g.reader(t)
	if err := read("gone"); err != nil {
		t.Fatal(err)
	}

	g.open = false
	if err := read("mine"); err != nil {
		t.Errorf("after it, a request has no ticket: %v", err)
	}
}

// A deployment that mints no tickets is asked one time.
func TestMintingOffIsAskedOnce(t *testing.T) {
	for _, body := range []string{`{"error":"ticket minting not enabled"}`, "ticket minting not enabled\n"} {
		g := &ticketRig{status: http.StatusNotFound, body: body, open: true}
		read := g.reader(t)
		for range 3 {
			if err := read("gone"); err != nil {
				t.Fatal(err)
			}
		}

		if g.asked != 1 {
			t.Errorf("%q: asked %d times", body, g.asked)
		}
	}
}
