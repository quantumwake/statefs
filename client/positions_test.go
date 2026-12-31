package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

// positionsService is a stub query service. A new one answers view_rows to
// a request with positions. An old one does what a service does with a field
// it does not know: it ignores it and answers over every row.
type positionsService struct {
	old  bool
	sent map[string]any // the last request's body
}

func (s *positionsService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.sent = map[string]any{}
	_ = json.NewDecoder(r.Body).Decode(&s.sent)
	narrowed := s.sent["positions"] != nil && !s.old
	if narrowed {
		w.Header().Set("Statefs-View-Rows", "0")
	}

	w.Header().Set("Statefs-Types-From-Sample", "true")
	if r.URL.Path == "/api/v1/query/export" {
		_, _ = w.Write(testParquet)
		return
	}

	if s.sent["format"] == "ndjson" {
		fmt.Fprintln(w, `{"n":1}`)
		return
	}

	answer := map[string]any{"columns": []string{"n"}, "rows": [][]any{{1}}, "scanned": 9, "elapsed": "1ms", "types_from_sample": true}
	if narrowed {
		answer["view_rows"] = 0
	}

	w.Header().Del("Statefs-View-Rows") // the JSON answer carries it in the body only
	_ = json.NewEncoder(w).Encode(answer)
}

// positionsClient answers a client and the base of its requests to s.
func positionsClient(t *testing.T, s *positionsService) (*Client, QueryRequest) {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c := New("http://directory.invalid", "", nil)
	c.Bearer = "tok"
	return c, QueryRequest{Namespace: "ns-1", SQL: "SELECT n FROM rows", QueryURL: srv.URL}
}

// TestPositions_SentAndAnswered: the ranges go out as pairs, and a view of
// 0 rows is an answer, not a missing number.
func TestPositions_SentAndAnswered(t *testing.T) {
	service := &positionsService{}
	c, req := positionsClient(t, service)
	req.Positions = [][2]int64{{0, 9}, {20, 29}}
	ctx := context.Background()

	res, err := c.Query(ctx, req)
	if err != nil || res.ViewRows == nil || *res.ViewRows != 0 || !res.TypesFromSample {
		t.Fatalf("Query: %+v %v", res, err)
	}

	if want := []any{[]any{0.0, 9.0}, []any{20.0, 29.0}}; !reflect.DeepEqual(service.sent["positions"], want) {
		t.Fatalf("sent positions %v, want %v", service.sent["positions"], want)
	}

	rows := 0
	if err := c.QueryRows(ctx, req, func(map[string]any) error { rows++; return nil }); err != nil || rows != 1 {
		t.Fatalf("QueryRows: %d rows, %v", rows, err)
	}

	var out bytes.Buffer
	exported, err := c.Export(ctx, req, &out, nil)
	if err != nil || exported.ViewRows == nil || *exported.ViewRows != 0 || !exported.TypesFromSample || out.Len() != len(testParquet) {
		t.Fatalf("Export: %+v %v", exported, err)
	}
}

// TestPositions_OldServiceIsAnError: the rows of a service that ignored the
// positions never reach the caller, on any of the three calls.
func TestPositions_OldServiceIsAnError(t *testing.T) {
	c, req := positionsClient(t, &positionsService{old: true})
	ctx := context.Background()

	// An empty list is still a request with positions.
	for _, positions := range [][][2]int64{{{0, 9}}, {}} {
		req.Positions = positions
		if res, err := c.Query(ctx, req); !errors.Is(err, ErrPositionsUnsupported) || res != nil {
			t.Fatalf("Query(%v): %+v %v", positions, res, err)
		}

		rows := 0
		if err := c.QueryRows(ctx, req, func(map[string]any) error { rows++; return nil }); !errors.Is(err, ErrPositionsUnsupported) || rows != 0 {
			t.Fatalf("QueryRows(%v): %d rows, %v", positions, rows, err)
		}

		var out bytes.Buffer
		if _, err := c.Export(ctx, req, &out, nil); !errors.Is(err, ErrPositionsUnsupported) || out.Len() != 0 {
			t.Fatalf("Export(%v): %d bytes, %v", positions, out.Len(), err)
		}
	}
}

// TestPositions_NotAsked: without positions the field is not sent, and an
// old service serves the client as before.
func TestPositions_NotAsked(t *testing.T) {
	service := &positionsService{old: true}
	c, req := positionsClient(t, service)
	res, err := c.Query(context.Background(), req)
	if err != nil || res.ViewRows != nil || len(res.Rows) != 1 {
		t.Fatalf("Query: %+v %v", res, err)
	}

	if _, sent := service.sent["positions"]; sent {
		t.Fatalf("positions was sent: %v", service.sent)
	}

	exported, err := c.Export(context.Background(), req, &bytes.Buffer{}, nil)
	if err != nil || exported.ViewRows != nil {
		t.Fatalf("Export: %+v %v", exported, err)
	}
}

// TestDropToken_SignsInAgain: the next call has a new sign-in token, and
// the namespace's ticket is still there.
func TestDropToken_SignsInAgain(t *testing.T) {
	var exchanges, tickets atomic.Int32
	var last atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("acting-%d", exchanges.Add(1)), "expires_in": 900})
		case "/auth/ticket":
			tickets.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "t", "exp": int64(1) << 40})
		default:
			last.Store(r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]string{"url": "http://query.example.test"})
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(srv.URL, "", nil)
	c.Credentials = Credentials{APIKey: "durable-key"}
	call := func() string {
		if _, err := c.QueryEndpoint(ctx); err != nil {
			t.Fatal(err)
		}

		if _, err := c.grantTicket(ctx, "ns", "read"); err != nil {
			t.Fatal(err)
		}

		return last.Load().(string)
	}

	call()
	if got := call(); got != "Bearer acting-1" {
		t.Fatalf("a kept token: %q", got)
	}

	c.DropToken()
	if got := call(); got != "Bearer acting-2" || tickets.Load() != 1 {
		t.Fatalf("after DropToken: %q, %d tickets minted; want a new token and the same ticket", got, tickets.Load())
	}

	// A pre-issued Bearer is the caller's own: it stays, and nothing signs in.
	fixed := New(srv.URL, "", nil)
	fixed.Bearer = "pre-issued"
	fixed.DropToken()
	if _, err := fixed.QueryEndpoint(ctx); err != nil || last.Load() != "Bearer pre-issued" || exchanges.Load() != 2 {
		t.Fatalf("a pre-issued Bearer after DropToken: %v, sent %q, %d exchanges", err, last.Load(), exchanges.Load())
	}
}
