package postgres

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestAccessViewsFaults drives each error return of the access views with
// the fault driver: a failed statement, a failed Scan, an iteration error,
// and a failed commit. Each one is an error to the caller, never a page.
func TestAccessViewsFaults(t *testing.T) {
	hook := &faultHook{}
	f, tenantID, ada := faultWorld(t, hook)
	team := f.makeTeam(tenantID, "reviewers")
	f.addToTeam(team, tenantID, ada.ID)
	f.teamGrant(team, "pins", cluster.GrantWrite, []string{"post.decision"})
	if page, err := f.store.SeatAccess(f.ctx, tenantID, ada.ID, "", 0); err != nil || len(page.Facts) != 1 || len(page.Facts[0].Teams) != 1 {
		t.Fatalf("seed: %+v %v", page, err)
	}

	// The statements, by a piece of their text that only they hold.
	const (
		seatPage = "ORDER BY p.namespace"
		nsPage   = "ORDER BY i.username"
		facts    = "LEFT JOIN LATERAL"
		teams    = `ORDER BY pair.ord, t.name COLLATE "C"`
	)
	reads := map[string]func() (AccessPage, error){
		"seat":      func() (AccessPage, error) { return f.store.SeatAccess(f.ctx, tenantID, ada.ID, "", 0) },
		"namespace": func() (AccessPage, error) { return f.store.NamespaceAccess(f.ctx, tenantID, "pins", "", "", 0) },
	}
	cases := []struct {
		name, view string
		set        func()
	}{
		{"seat page query", "seat", func() { hook.queryContains = seatPage }},
		{"seat page scan", "seat", func() { hook.scanContains, hook.scanCol, hook.scanVal = seatPage, 0, nil }},
		{"seat page next", "seat", func() { hook.nextErrContains = seatPage }},
		{"namespace page query", "namespace", func() { hook.queryContains = nsPage }},
		{"namespace page scan", "namespace", func() { hook.scanContains, hook.scanCol, hook.scanVal = nsPage, 0, nil }},
		{"namespace page next", "namespace", func() { hook.nextErrContains = nsPage }},
		{"facts query", "seat", func() { hook.queryContains = facts }},
		{"facts scan", "seat", func() { hook.scanContains, hook.scanCol, hook.scanVal = facts, 0, "not a number" }},
		{"facts next", "seat", func() { hook.nextErrContains = facts }},
		{"teams query", "namespace", func() { hook.queryContains = teams }},
		{"teams scan", "seat", func() { hook.scanContains, hook.scanCol, hook.scanVal = teams, 0, "not a number" }},
		{"teams next", "seat", func() { hook.nextErrContains = teams }},
		{"commit", "seat", func() { hook.failCommit = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*hook = faultHook{}
			c.set()
			defer func() { *hook = faultHook{} }()
			page, err := reads[c.view]()
			if err == nil {
				t.Fatalf("no error, page %+v", page)
			}

			if len(page.Facts) != 0 {
				t.Fatalf("an error with a page of %d facts", len(page.Facts))
			}
		})
	}

	// The transaction itself cannot begin on a cancelled context.
	dead, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, err := f.store.SeatAccess(dead, tenantID, ada.ID, "", 0); err == nil {
		t.Fatal("a cancelled read began a page")
	}
}
