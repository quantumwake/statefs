package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// trashDirectory answers route, DELETE, the trash listing and restore.
// immediate makes DELETE answer as a directory with no trash store.
func trashDirectory(t *testing.T, routes *atomic.Int32, immediate bool) *httptest.Server {
	t.Helper()
	purge := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"):
			routes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g1", "base_url": "http://member-a"})
		case r.Method == http.MethodDelete && immediate:
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": "ns", "complete": false, "pending": []string{"m-2"}, "members": map[string]string{"m-1": "deleted"}})
		case r.Method == http.MethodDelete:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": "ns", "deleted_at": purge.Add(-30 * 24 * time.Hour), "purge_after": purge, "days_left": 30,
				"members": map[string]string{"m-1": "cordoned"},
			})
		case r.Method == http.MethodGet && r.URL.Query().Get("deleted") == "true":
			_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": []map[string]any{{"namespace": "ns", "purge_after": purge, "days_left": 30}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cluster/namespaces/ns/restore":
			_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "restored": true, "cordoned": true})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"namespace not in the trash"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A delete drops the cached route: the next Route asks the directory
// again, so a stale handle cannot reach the old leader.
func TestDeleteDropsTheCachedRoute(t *testing.T) {
	var routes atomic.Int32
	srv := trashDirectory(t, &routes, false)
	c := New(srv.URL, "", srv.Client())
	c.Bearer = "pre-issued"
	c.Cache = NewDiskCache(t.TempDir(), "test")
	ctx := context.Background()

	for range 2 {
		if _, err := c.Route(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	if n := routes.Load(); n != 1 {
		t.Fatalf("route asked %d times before the delete, want 1 (cached)", n)
	}

	del, err := c.DeleteNamespaceResult(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}

	if !del.Trashed || del.DaysLeft != 30 || del.Members["m-1"] != "cordoned" {
		t.Fatalf("delete answer: %+v", del)
	}

	if _, err := c.Route(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if n := routes.Load(); n != 2 {
		t.Fatalf("route asked %d times after the delete, want 2 (cache dropped)", n)
	}
}

// A directory with no trash answers an immediate teardown: Trashed is
// false and the pending members are named.
func TestDeleteWithoutATrash(t *testing.T) {
	var routes atomic.Int32
	srv := trashDirectory(t, &routes, true)
	c := New(srv.URL, "", srv.Client())
	del, err := c.DeleteNamespaceResult(context.Background(), "ns")
	if err != nil {
		t.Fatal(err)
	}

	if del.Trashed || del.Namespace != "ns" || del.Complete || len(del.Pending) != 1 {
		t.Fatalf("immediate delete answer: %+v", del)
	}

	members, err := c.DeleteNamespace(context.Background(), "ns")
	if err != nil || members["m-1"] != "deleted" {
		t.Fatalf("DeleteNamespace: %v (%v)", members, err)
	}
}

// Trash and RestoreNamespace decode the directory's answers; a restore
// outside the trash is an error.
func TestTrashAndRestore(t *testing.T) {
	var routes atomic.Int32
	srv := trashDirectory(t, &routes, false)
	c := New(srv.URL, "", srv.Client())
	ctx := context.Background()

	recs, err := c.Trash(ctx)
	if err != nil || len(recs) != 1 || recs[0].Namespace != "ns" || recs[0].DaysLeft != 30 {
		t.Fatalf("trash: %+v (%v)", recs, err)
	}

	out, err := c.RestoreNamespace(ctx, "ns")
	if err != nil || !out.Restored || !out.Cordoned {
		t.Fatalf("restore: %+v (%v)", out, err)
	}

	if _, err := c.RestoreNamespace(ctx, "other"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("restore outside the trash: %v, want 404", err)
	}
}
