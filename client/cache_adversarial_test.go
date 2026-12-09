package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A cache directory that already exists wide open (another process, an old
// umask, a careless mkdir): a ticket file inside is 0600, but anyone who can
// write the directory can rename their own file over it — a planted route
// sends the next request, ticket and all, to a member of their choosing.
func TestACacheDirectoryLeftWideOpenIsNotUsed(t *testing.T) {
	base := t.TempDir()
	d := NewDiskCache(base, "someone")
	if err := os.MkdirAll(d.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d.dir, 0o777); err != nil {
		t.Fatal(err)
	}

	d.Put("k", []byte("ticket"), time.Now().Add(time.Minute))
	if _, ok := d.Get("k"); ok {
		t.Fatalf("a value was served from a directory with mode %o", 0o777)
	}
}

// A symlink where a cache file should be: Get must not follow it.
func TestACacheFileThatIsASymlinkIsNotUsed(t *testing.T) {
	base := t.TempDir()
	d := NewDiskCache(base, "someone")
	d.Put("other", []byte("{\"value\":\"b3RoZXI=\"}"), time.Now().Add(time.Minute))
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(d.path("other"), d.path("k")); err != nil {
		t.Fatal(err)
	}

	if _, ok := d.Get("k"); ok {
		t.Fatal("Get followed a symlink in the cache directory")
	}

	_ = filepath.Base
}

// A 401 from a member means the grant was revoked mid-TTL. The client's
// retry path calls dropTicket and mints again — but dropTicket clears only
// the in-memory copy, so the next mint reads the SAME revoked ticket back
// from disk and presents it again. Across processes the revocation is never
// honoured at all until the ticket expires.
func TestARevokedTicketIsNotReadBackFromDisk(t *testing.T) {
	d := newFakeDirectory(t)
	cache := NewDiskCache(t.TempDir(), "ana@example")
	c := d.client(cache)

	if _, err := c.grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	c.dropTicket("ns") // what the 401 path does before it retries
	if _, err := c.grantTicket(context.Background(), "ns", "read"); err != nil {
		t.Fatal(err)
	}

	if n := d.tickets.Load(); n != 2 {
		t.Fatalf("mints = %d: after a revocation the ticket was read back from disk instead of minted again", n)
	}
}

// The identity a caller passes to NewDiskCache is the first wall, and it
// is only a string: a caller that hands the same string to two different
// credentials - or an empty tenant to an identity that sits in several -
// would share tickets between them. The credential itself is in the key
// as a second wall the caller cannot take down, so the sharing cannot
// happen however the caller names things.
func TestTwoCredentialsDoNotShareAKeyEvenUnderOneIdentity(t *testing.T) {
	a := &Client{Directory: "https://directory.example.com", Credentials: Credentials{Username: "alice", Password: "x", Tenant: "acme"}}
	b := &Client{Directory: "https://directory.example.com", Credentials: Credentials{Username: "bob", Password: "x", Tenant: "acme"}}

	if a.ticketKey("ns1", "read") == b.ticketKey("ns1", "read") {
		t.Fatal("two usernames share one ticket key")
	}

	if a.routeKey("ns1") == b.routeKey("ns1") {
		t.Fatal("two usernames share one route key")
	}

	// Same user, different acting tenant: also a different key, because
	// the grant differs.
	c := &Client{Directory: "https://directory.example.com", Credentials: Credentials{Username: "alice", Password: "x", Tenant: "other"}}
	if a.ticketKey("ns1", "read") == c.ticketKey("ns1", "read") {
		t.Fatal("two tenants share one ticket key")
	}
}

// A cache key is passed around and may be logged by a caller that wants
// to; an API key has no business travelling in one.
func TestACacheKeyDoesNotCarryTheCredential(t *testing.T) {
	c := &Client{Directory: "https://directory.example.com", Credentials: Credentials{APIKey: "sk-live-do-not-log-me"}}
	for _, key := range []string{c.ticketKey("ns1", "read"), c.routeKey("ns1")} {
		if strings.Contains(key, "sk-live-do-not-log-me") {
			t.Fatalf("the credential is spelled in a cache key: %q", key)
		}
	}
}

// The wide-open-directory test above passes if EITHER side refuses, so it
// cannot say which one does the refusing: with Get's check removed, Put
// declines to write and Get finds nothing; with Put's removed, Get
// declines to read. Each guard hides the other's absence. These two pin
// the sides separately.
//
// Get's side: a file planted directly in a wide-open directory - which is
// what an attacker does, rather than going through Put - must not be
// served.
func TestGetRefusesAPlantedFileInAWideOpenDirectory(t *testing.T) {
	base := t.TempDir()
	d := NewDiskCache(base, "someone")
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Written while the directory is still private, so the file itself is
	// beyond reproach: 0600, regular, unexpired. The directory is what is
	// wrong.
	d.Put("k", []byte("ticket"), time.Now().Add(time.Minute))
	if _, ok := d.Get("k"); !ok {
		t.Fatal("the value is not there to begin with; this test would prove nothing")
	}

	if err := os.Chmod(d.dir, 0o777); err != nil {
		t.Fatal(err)
	}

	if _, ok := d.Get("k"); ok {
		t.Fatal("Get served a file from a directory anyone can write")
	}
}

// Put's side: writing a ticket into a directory anyone can write is
// handing it over, so it must not be written at all.
func TestPutWritesNothingIntoAWideOpenDirectory(t *testing.T) {
	base := t.TempDir()
	d := NewDiskCache(base, "someone")
	if err := os.MkdirAll(d.dir, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(d.dir, 0o777); err != nil {
		t.Fatal(err)
	}

	d.Put("k", []byte("ticket"), time.Now().Add(time.Minute))

	// Read the directory rather than calling Get, so Get's own refusal
	// cannot stand in for Put's.
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Fatalf("Put left %d file(s) in a directory anyone can write", len(entries))
	}
}

// A directory that is private but belongs to somebody else is still
// somebody else's: they can replace what is in it. A test cannot create
// one without being root, so the ownership answer is driven directly -
// what this pins is that usable() consults it at all, not the uid
// comparison, which stays a one-liner exercised only in the field.
func TestADirectoryOwnedBySomebodyElseIsNotUsed(t *testing.T) {
	prev := dirOwnedByUs
	dirOwnedByUs = func(os.FileInfo) bool { return false }
	t.Cleanup(func() { dirOwnedByUs = prev })

	base := t.TempDir()
	d := NewDiskCache(base, "someone")
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	d.Put("k", []byte("ticket"), time.Now().Add(time.Minute))

	entries, err := os.ReadDir(d.dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Fatalf("Put wrote into a directory owned by somebody else (%d file(s))", len(entries))
	}

	if _, ok := d.Get("k"); ok {
		t.Fatal("Get served a value from a directory owned by somebody else")
	}
}
