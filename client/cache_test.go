package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// directory is a stand-in for the real one: it counts what it is asked,
// which is the whole point of a cache.
type fakeDirectory struct {
	routes  atomic.Int32
	tickets atomic.Int32
	exp     time.Time
	server  *httptest.Server
}

func newFakeDirectory(t *testing.T) *fakeDirectory {
	t.Helper()
	d := &fakeDirectory{exp: time.Now().Add(5 * time.Minute)}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"):
			d.routes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": "ns", "node_id": "g1", "base_url": "http://member-a",
				"primary": map[string]string{"base_url": "http://member-a", "control_url": "http://member-a-int"},
			})
		case r.URL.Path == "/auth/ticket":
			d.tickets.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "tkt." + r.URL.Query().Get("verbs"), "exp": d.exp.Unix()})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(d.server.Close)
	return d
}

// a client that acts as a customer identity, so tickets are minted at all.
func (d *fakeDirectory) client(cache Cache) *Client {
	c := New(d.server.URL, "", d.server.Client())
	c.Bearer = "pre-issued"
	c.Cache = cache
	return c
}

// The contract the whole design rests on: with no Cache, nothing changes
// and nothing is written anywhere.
func TestWithoutACacheNothingIsKeptAndTheDirectoryIsAskedEachTime(t *testing.T) {
	d := newFakeDirectory(t)
	dir := t.TempDir()

	for range 3 {
		c := d.client(nil) // a new process, three times over
		if _, err := c.Route(context.Background(), "ns"); err != nil {
			t.Fatal(err)
		}
	}

	if n := d.routes.Load(); n != 3 {
		t.Fatalf("the directory was asked %d times without a cache, want 3", n)
	}

	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("a client with no cache wrote %d files", len(entries))
	}
}

// The saving: a second process reuses the first one's answers.
func TestASecondProcessReusesTheRouteAndTheTicket(t *testing.T) {
	d := newFakeDirectory(t)
	cache := NewDiskCache(t.TempDir(), "ana@example")

	for range 4 {
		c := d.client(cache)
		if _, err := c.Route(context.Background(), "ns"); err != nil {
			t.Fatal(err)
		}

		if _, err := c.grantTicket(context.Background(), "ns", "read"); err != nil {
			t.Fatal(err)
		}
	}

	if n := d.routes.Load(); n != 1 {
		t.Fatalf("the route was resolved %d times across four processes, want 1", n)
	}

	if n := d.tickets.Load(); n != 1 {
		t.Fatalf("the ticket was minted %d times across four processes, want 1", n)
	}
}

// A ticket is per verb. A read ticket presented for a write is a refusal
// at the member and a confusing one, so the cache must never do it.
func TestAReadTicketIsNeverUsedForAWrite(t *testing.T) {
	d := newFakeDirectory(t)
	cache := NewDiskCache(t.TempDir(), "ana@example")

	c := d.client(cache)
	read, err := c.grantTicket(context.Background(), "ns", "read")
	if err != nil {
		t.Fatal(err)
	}

	write, err := d.client(cache).grantTicket(context.Background(), "ns", "write")
	if err != nil {
		t.Fatal(err)
	}

	if read == write {
		t.Fatalf("the same ticket %q served both verbs", read)
	}

	if n := d.tickets.Load(); n != 2 {
		t.Fatalf("mints = %d, want one per verb", n)
	}
}

// Two identities on one machine must not see each other's tickets: a
// ticket is also a MAC key.
func TestTwoIdentitiesDoNotShareACache(t *testing.T) {
	d := newFakeDirectory(t)
	dir := t.TempDir()

	if _, err := d.client(NewDiskCache(dir, "ana@example")).grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	if _, err := d.client(NewDiskCache(dir, "bob@example")).grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	if n := d.tickets.Load(); n != 2 {
		t.Fatalf("mints = %d: the second identity was handed the first one's ticket", n)
	}
}

// An identity is required, because a cache without one would be shared by
// everyone using that directory.
func TestACacheWithoutAnIdentityIsNoCache(t *testing.T) {
	if NewDiskCache(t.TempDir(), "") != nil {
		t.Fatal("a cache was built with no identity to scope it")
	}

	if NewDiskCache("", "ana") != nil {
		t.Fatal("a cache was built with no directory")
	}
}

// A ticket past its life is not presented; the directory is asked again.
func TestAnExpiredTicketIsNotReused(t *testing.T) {
	d := newFakeDirectory(t)
	d.exp = time.Now().Add(20 * time.Second) // inside the 30s refresh margin
	cache := NewDiskCache(t.TempDir(), "ana@example")

	for range 2 {
		if _, err := d.client(cache).grantTicket(context.Background(), "ns", "read"); err != nil {
			t.Fatal(err)
		}
	}

	if n := d.tickets.Load(); n != 2 {
		t.Fatalf("mints = %d: a ticket inside its refresh margin was reused", n)
	}
}

// A file someone else can read is treated as compromised, not reused.
func TestAWidenedCacheFileIsDropped(t *testing.T) {
	d := newFakeDirectory(t)
	dir := t.TempDir()
	cache := NewDiskCache(dir, "ana@example")

	if _, err := d.client(cache).grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	var files []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			files = append(files, p)
		}

		return nil
	})

	if len(files) != 1 {
		t.Fatalf("cache files = %d, want 1", len(files))
	}

	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Fatalf("a ticket was written %v, want 0600", info.Mode().Perm())
	}

	if err := os.Chmod(files[0], 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := d.client(cache).grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	if n := d.tickets.Load(); n != 2 {
		t.Fatalf("mints = %d: a world-readable ticket was reused", n)
	}
}

// A 307 means the leader moved: the route is wrong and the ticket is not.
func TestARedirectDropsTheRouteAndKeepsTheTicket(t *testing.T) {
	d := newFakeDirectory(t)
	cache := NewDiskCache(t.TempDir(), "ana@example")
	c := d.client(cache)

	if _, err := c.Route(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if _, err := c.grantTicket(context.Background(), "ns", "write"); err != nil {
		t.Fatal(err)
	}

	c.dropRoute("ns")

	if _, ok := c.cachedRoute("ns"); ok {
		t.Fatal("the route survived the redirect that said it was wrong")
	}

	if _, _, ok := c.cachedTicket("ns", "write"); !ok {
		t.Fatal("the ticket was thrown away with the route; it is per namespace and verb, not per member")
	}
}
