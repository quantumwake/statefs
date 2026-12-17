package member

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// fakeMemberServer is a member as the Source reaches it: it verifies the
// ticket exactly as a member does, records the via header beside the
// subject, serves a tail of the frames it is given, and pages its rows.
type fakeMemberServer struct {
	t        *testing.T
	verifier *ticket.Verifier
	mu       sync.Mutex
	seen     []string // "subject via" per request
	frames   []string
	refuse   string // a code: refuse every tail with 503 and it
	rows     []types.Record
}

func (f *fakeMemberServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/state/{ns}/events", func(w http.ResponseWriter, r *http.Request) {
		tk, err := f.verifier.VerifyRequest(r, r.PathValue("ns"), ticket.VerbRead, nil, time.Now())
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.seen = append(f.seen, tk.Sub+" "+r.Header.Get(ViaHeader))
		refuse, frames := f.refuse, f.frames
		f.mu.Unlock()
		if refuse != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"error":"no","code":%q}`, refuse)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		for _, fr := range frames {
			fmt.Fprint(w, fr)
			_ = rc.Flush()
		}
	})
	mux.HandleFunc("GET /api/v1/state/{ns}", func(w http.ResponseWriter, r *http.Request) {
		tk, err := f.verifier.VerifyRequest(r, r.PathValue("ns"), ticket.VerbRead, nil, time.Now())
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.seen = append(f.seen, tk.Sub+" "+r.Header.Get(ViaHeader))
		rows := f.rows
		f.mu.Unlock()
		var offset, limit int64
		fmt.Sscan(r.URL.Query().Get("offset"), &offset)
		fmt.Sscan(r.URL.Query().Get("limit"), &limit)
		end := min(offset+limit, int64(len(rows)))
		if offset > end {
			offset = end
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"records":%s,"total_rows":%d,"has_more":%v,"next_offset":%d}`, jsonRows(rows[offset:end]), len(rows), end < int64(len(rows)), end)
	})
	return mux
}

func jsonRows(rows []types.Record) string {
	s := "["
	for i, r := range rows {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf(`{"i":%v}`, r["i"])
	}
	return s + "]"
}

func rig(t *testing.T) (*fakeMemberServer, *httptest.Server, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(nil)
	f := &fakeMemberServer{t: t, verifier: ticket.NewVerifier(pub, 30*time.Second)}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, srv, priv
}

func credFor(t *testing.T, priv ed25519.PrivateKey, subject, ns string) upstream.Credential {
	t.Helper()
	exp := time.Now().Add(time.Minute)
	raw, err := ticket.Mint(priv, ticket.Payload{Sub: subject, User: subject, Namespace: ns, Verbs: []string{ticket.VerbRead}, Exp: exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return upstream.Credential{Raw: raw, Exp: exp, Subject: subject}
}

// The tail is opened under the viewer's ticket, under exactly the check a
// member makes, and carries the via header; opened fires on the member's
// 200; the rows land and a clean end answers the position reached.
func TestATailIsSignedWithTheViewersTicketAndSaysVia(t *testing.T) {
	f, srv, priv := rig(t)
	f.frames = []string{
		"event: rows\nid: 2\ndata: {\"offset\":0,\"records\":[{\"i\":0},{\"i\":1}]}\n\n",
		"event: expired\ndata: {\"exp\":1}\n\n",
	}
	s := &Source{Replica: "r1"}
	var openedAt, rowsAt time.Time
	var n int
	at, err := s.Tail(context.Background(), srv.URL, "ns", 0, credFor(t, priv, "alice", "ns"), func() { openedAt = time.Now() }, func(_ int64, records []types.Record) error {
		n += len(records)
		rowsAt = time.Now()
		return nil
	})
	if err != nil || at != 2 || n != 2 {
		t.Fatalf("tail: at=%d n=%d err=%v", at, n, err)
	}
	if openedAt.IsZero() || openedAt.After(rowsAt) {
		t.Fatal("opened must fire on the member's status line, before any row")
	}
	if len(f.seen) != 1 || f.seen[0] != "alice stream-proxy/r1" {
		t.Fatalf("the member saw %v, want alice's ticket with the via header", f.seen)
	}
}

// A ticket for another namespace is refused by the member as it would be
// for the viewer itself: the proxy widened nothing (I-1 at the upstream).
func TestTheMemberRefusesATicketForAnotherNamespaceThroughTheProxy(t *testing.T) {
	_, srv, priv := rig(t)
	s := &Source{Replica: "r1"}
	_, err := s.Tail(context.Background(), srv.URL, "ns", 0, credFor(t, priv, "alice", "other"), func() {}, func(int64, []types.Record) error { return nil })
	var refused *upstream.RefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v, want a 401 refusal", err)
	}
}

// A member out of slots answers before the first byte: the Source returns
// the member's own code, and opened never fires.
func TestARefusedTailCarriesTheMembersCode(t *testing.T) {
	f, srv, priv := rig(t)
	f.refuse = "events_cap"
	s := &Source{Replica: "r1"}
	opened := false
	_, err := s.Tail(context.Background(), srv.URL, "ns", 0, credFor(t, priv, "alice", "ns"), func() { opened = true }, func(int64, []types.Record) error { return nil })
	var refused *upstream.RefusedError
	if !errors.As(err, &refused) || refused.Code != "events_cap" || refused.Status != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want RefusedError 503 events_cap", err)
	}
	if opened {
		t.Fatal("opened fired on a refusal")
	}
}

// A moved end is typed, with the head the member named.
func TestAMovedEndIsTyped(t *testing.T) {
	f, srv, priv := rig(t)
	f.frames = []string{"event: moved\ndata: {\"reason\":\"not_here\",\"head\":7}\n\n"}
	s := &Source{Replica: "r1"}
	at, err := s.Tail(context.Background(), srv.URL, "ns", 9, credFor(t, priv, "alice", "ns"), func() {}, func(int64, []types.Record) error { return nil })
	var moved *upstream.MovedError
	if !errors.As(err, &moved) || moved.Head == nil || *moved.Head != 7 {
		t.Fatalf("err = %v (at %d), want MovedError with head 7", err, at)
	}
}

// A member of the old node group refuses the ticket after a move (RFC-0036):
// that is a moved end, so the resolver forgets the member.
func TestAWrongGroupRefusalIsMoved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte(`{"error":"another group","code":"wrong_group"}`))
	}))
	defer srv.Close()
	_, _, priv := rig(t)
	s := &Source{Replica: "r1"}
	_, err := s.Tail(context.Background(), srv.URL, "ns", 3, credFor(t, priv, "alice", "ns"), func() { t.Error("opened fired") }, func(int64, []types.Record) error { return nil })
	var moved *upstream.MovedError
	if !errors.As(err, &moved) {
		t.Fatalf("err = %v, want MovedError", err)
	}
}

// The backfill pages [from, end) under the joiner's own ticket, with the
// via header, and never asks the member for its head.
func TestAPageIsSignedWithTheJoinersTicket(t *testing.T) {
	f, srv, priv := rig(t)
	for i := 0; i < 10; i++ {
		f.rows = append(f.rows, types.Record{"i": i})
	}
	s := &Source{Replica: "r2", PageSize: 3}
	var got []int64
	err := s.Page(context.Background(), srv.URL, "ns", 2, 8, credFor(t, priv, "bob", "ns"), func(offset int64, records []types.Record) error {
		for i := range records {
			got = append(got, offset+int64(i))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 || got[0] != 2 || got[5] != 7 {
		t.Fatalf("paged %v, want 2..7", got)
	}
	for _, seen := range f.seen {
		if seen != "bob stream-proxy/r2" {
			t.Fatalf("a page request was %q, want bob's ticket with the via header", seen)
		}
	}
}

// A page that the member refuses because the namespace moved is a move, not a
// broken member: the viewer connects again and gets the new group.
func TestAPageFromTheOldGroupIsAMove(t *testing.T) {
	for code, want := range map[string]bool{ticket.CodeWrongGroup: true, "something_else": false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusMisdirectedRequest)
			fmt.Fprintf(w, `{"error":"no","code":%q}`, code)
		}))
		defer srv.Close()

		s := &Source{Replica: "r1"}
		err := s.Page(context.Background(), srv.URL, "ns", 0, 5, upstream.Credential{Raw: "e30.AAAA"}, func(int64, []types.Record) error { return nil })
		var moved *upstream.MovedError
		if err == nil || errors.As(err, &moved) != want {
			t.Errorf("%s: err = %v, moved = %v, want %v", code, err, !want, want)
		}
	}
}
