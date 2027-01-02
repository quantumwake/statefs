package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
)

// The Go SDK's trash calls (client/trash.go) — the ones `statefs delete`,
// `statefs trash` and `statefs restore` use — against the real directory,
// on the trash harness (trash_test.go): bob owns the namespace, carol is a
// plain member of the same tenant, dave holds a read grant, mallory is
// another tenant's admin.
func TestTrashThroughTheGoClient(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "sdk-life", "SDK Life")
	ctx := context.Background()
	as := func(tok string) *client.Client {
		c := client.New(w.ts.URL, "", nil)
		c.Bearer = tok
		return c
	}

	// A non-owner cannot delete: not a peer, not a grantee, not another
	// tenant's admin. The namespace stays live.
	for _, who := range []struct{ name, tok, want string }{
		{"peer", w.peer, "HTTP 403"},
		{"grantee", w.grantee, "HTTP 403"},
		{"alien", w.alien, "HTTP 404"},
	} {
		_, err := as(who.tok).DeleteNamespaceResult(ctx, "sdk-life")
		if err == nil || !strings.Contains(err.Error(), who.want) {
			t.Fatalf("%s delete: %v, want a refusal (%s)", who.name, err, who.want)
		}
	}

	if n := w.foundByName(t, w.owner, "SDK"); n != 1 {
		t.Fatalf("a refused delete hid the namespace: found %d", n)
	}

	// The owner deletes: to the trash, with the purge date.
	owner := as(w.owner)
	del, err := owner.DeleteNamespaceResult(ctx, "sdk-life")
	if err != nil {
		t.Fatalf("owner delete: %v", err)
	}

	if !del.Trashed || del.Namespace != "sdk-life" || del.DaysLeft != 30 || del.Already {
		t.Fatalf("delete answer: %+v", del)
	}

	if d := del.PurgeAfter.Sub(del.DeletedAt); d != 30*24*time.Hour {
		t.Fatalf("purge_after - deleted_at = %v, want the 30-day default", d)
	}

	// A second delete is idempotent and keeps the original dates.
	again, err := owner.DeleteNamespaceResult(ctx, "sdk-life")
	if err != nil || !again.Already || !again.PurgeAfter.Equal(del.PurgeAfter) {
		t.Fatalf("repeat delete: %+v (%v)", again, err)
	}

	// The trash: the owner and the admin see it; the peer does not.
	for _, who := range []struct {
		name, tok string
		sees      bool
	}{{"owner", w.owner, true}, {"admin", w.admin, true}, {"peer", w.peer, false}} {
		recs, err := as(who.tok).Trash(ctx)
		if err != nil {
			t.Fatalf("%s trash: %v", who.name, err)
		}

		if got := trashLists(recs, "sdk-life"); got != who.sees {
			t.Fatalf("%s trash lists sdk-life: %v, want %v (%+v)", who.name, got, who.sees, recs)
		}
	}

	// A non-owner cannot restore (the trash wall's uniform 404).
	if _, err := as(w.peer).RestoreNamespace(ctx, "sdk-life"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("peer restore: %v, want 404", err)
	}

	// The owner restores: listed again, out of the trash.
	rest, err := owner.RestoreNamespace(ctx, "sdk-life")
	if err != nil || !rest.Restored || rest.Cordoned {
		t.Fatalf("owner restore: %+v (%v)", rest, err)
	}

	if n := w.foundByName(t, w.owner, "SDK"); n != 1 {
		t.Fatalf("restored namespace not found by name: %d", n)
	}

	recs, err := owner.Trash(ctx)
	if err != nil || trashLists(recs, "sdk-life") {
		t.Fatalf("restored namespace still in the trash: %+v (%v)", recs, err)
	}

	// The old DeleteNamespace keeps its signature and answers the members.
	if _, err := owner.DeleteNamespace(ctx, "sdk-life"); err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}

	if _, err := owner.RestoreNamespace(ctx, "sdk-life"); err != nil {
		t.Fatalf("restore after DeleteNamespace: %v", err)
	}
}

// The operator lists a tenant's trash by naming it (?tenant=), as
// statefs-admin's console door does.
func TestTrashOperatorNamesTheTenant(t *testing.T) {
	w := newTrashWorld(t)
	w.create(t, "op-life", "")
	w.del(t, w.owner, "op-life")
	wantStatus(t, opCall(t, w.ts, "GET", "/api/v1/cluster/namespaces?deleted=true&tenant=acme", ""), 200, "operator trash for acme")
	wantStatus(t, opCall(t, w.ts, "POST", "/api/v1/cluster/namespaces/op-life/restore?tenant=acme", ""), 200, "operator restore")
}

func trashLists(recs []client.TrashedNamespace, ns string) bool {
	for _, r := range recs {
		if r.Namespace == ns {
			return true
		}
	}

	return false
}
