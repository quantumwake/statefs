package postgres

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lib/pq"
)

// TestPGTenantDeleteRefusedWhileNamespacesRemain is SR-46: DeleteTenant used to remove only the tenant row, and
// the pin's tenant_id had no foreign key, so every namespace of a deleted
// tenant survived owned by nobody. Now the delete is refused, naming the
// namespaces, and succeeds once they are gone.
func TestPGTenantDeleteRefusedWhileNamespacesRemain(t *testing.T) {
	f := newFixture(t)
	acme := f.tenant("acme", "")
	for _, ns := range []string{"ns-b", "ns-a"} {
		f.pin(pinSpec{namespace: ns, tenantID: acme.ID})
	}

	removed, err := f.store.DeleteTenant(f.ctx, "acme")
	if removed || !errors.Is(err, ErrTenantHasNamespaces) {
		t.Fatalf("DeleteTenant = %v, %v; want refused with ErrTenantHasNamespaces", removed, err)
	}

	if !strings.Contains(err.Error(), "2 (ns-a, ns-b)") {
		t.Fatalf("refusal %q should give the count and the names in order", err)
	}

	if _, ok, _ := f.store.TenantBySlug(f.ctx, "acme"); !ok {
		t.Fatal("a refused delete still removed the tenant")
	}

	for _, ns := range []string{"ns-a", "ns-b"} {
		if err := f.store.Unpin(f.ctx, ns); err != nil {
			t.Fatalf("unpin %s: %v", ns, err)
		}
	}

	if removed, err := f.store.DeleteTenant(f.ctx, "acme"); err != nil || !removed {
		t.Fatalf("DeleteTenant of the emptied tenant = %v, %v; want removed", removed, err)
	}
}

// TestPGTenantDeleteNamesAtMostTwenty: the refusal's count is exact and
// its list is capped, so a tenant with thousands of namespaces answers
// one short line.
func TestPGTenantDeleteNamesAtMostTwenty(t *testing.T) {
	f := newFixture(t)
	big := f.tenant("big", "")
	for i := range tenantNamespacesShown + 3 {
		f.pin(pinSpec{namespace: fmt.Sprintf("ns-%02d", i), tenantID: big.ID})
	}

	_, err := f.store.DeleteTenant(f.ctx, "big")
	if !errors.Is(err, ErrTenantHasNamespaces) {
		t.Fatalf("DeleteTenant err = %v, want ErrTenantHasNamespaces", err)
	}

	if !strings.Contains(err.Error(), "23 (ns-00,") || !strings.Contains(err.Error(), "ns-19, and 3 more") {
		t.Fatalf("refusal %q should count 23, list the first 20 and say 3 more", err)
	}
}

// TestPGTenantForeignKeyBacksTheCheck: the database refuses the delete
// on its own, the guarantee behind DeleteTenant's check when a namespace
// is pinned between the check and the delete.
func TestPGTenantForeignKeyBacksTheCheck(t *testing.T) {
	f := newFixture(t)
	acme := f.tenant("acme", "")
	f.pin(pinSpec{namespace: "ns-a", tenantID: acme.ID})

	_, err := f.store.db.ExecContext(f.ctx, `DELETE FROM statefs_tenant WHERE id = $1`, acme.ID)
	var pqe *pq.Error
	if !errors.As(err, &pqe) || pqe.Code != "23503" {
		t.Fatalf("raw tenant delete err = %v, want foreign_key_violation (23503)", err)
	}
}
