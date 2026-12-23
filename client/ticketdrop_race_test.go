package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// interleave runs between at the start of Drop: where another goroutine
// can run after dropTicketVerb emptied the map and before it drops the disk.
type interleave struct {
	Cache
	between func()
}

func (i *interleave) Drop(key string) {
	if i.between != nil {
		f := i.between
		i.between = nil
		f()
	}
	i.Cache.Drop(key)
}

func TestADroppedTicketIsNotPutBackFromTheDisk(t *testing.T) {
	c, mints := kindsDirectory(t, `,"kinds":["post.comment"]`)
	seam := &interleave{Cache: NewDiskCache(t.TempDir(), "me")}
	c.Cache = seam

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"kind_not_allowed","error":"record 0: no","kind":"post.decision","row":0}`))
	}))
	defer member.Close()

	if _, _, err := c.WriteKinds(context.Background(), "ns"); err != nil { // ticket 1, in the map and on disk
		t.Fatal(err)
	}

	seam.between = func() { _, _ = c.grantTicket(context.Background(), "ns", "write") } // the other goroutine
	app := &Appender{c: c, namespace: "ns", url: member.URL}
	if _, err := app.Append(context.Background(), []types.Record{{"kind": "post.decision"}}); !IsKindNotAllowed(err) {
		t.Fatalf("err = %v", err)
	}

	_ = time.Now
	if _, _, err := c.WriteKinds(context.Background(), "ns"); err != nil || mints.Load() != 2 {
		t.Fatalf("WriteKinds after the refusal: %v, mints %d; want 2 (a new ticket)", err, mints.Load())
	}
}
