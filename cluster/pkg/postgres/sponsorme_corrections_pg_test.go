package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// A sponsored seat stores is_admin false. The route also refuses the flag.
// This is the store's own check.
func TestASponsoredSeatIsNotAnAdministrator(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "spadm-"+run, "Admin", nil)
	if err != nil {
		t.Fatal(err)
	}

	alice, err := s.CreateIdentity(ctx, "alice-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	seat, err := s.AddMembership(ctx, alice.ID, tn.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	agent, err := s.CreateIdentity(ctx, "scout-"+run, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	seated, err := s.AddSponsoredMembership(ctx, agent.ID, tn.ID, false, &alice.ID, seat.ID, false)
	if err != nil || seated.IsAdmin {
		t.Fatalf("seat %+v err %v, want is_admin false", seated, err)
	}

	var admin bool
	if err := s.db.QueryRowContext(ctx, `SELECT is_admin FROM statefs_membership WHERE id = $1`, seated.ID).Scan(&admin); err != nil || admin {
		t.Fatalf("stored is_admin %v err %v", admin, err)
	}
}

// An own key must name the caller's own seat. A key of one member that
// names another member's seat is refused, even when no route sends it.
func TestAnOwnKeyMustNameTheCallersSeat(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "ownkey-"+run, "Own", nil)
	if err != nil {
		t.Fatal(err)
	}

	mk := func(name, kind string) Identity {
		t.Helper()
		id, err := s.CreateIdentity(ctx, name+"-"+run, kind, nil)
		if err != nil {
			t.Fatal(err)
		}

		return id
	}

	alice, bob := mk("alice", "person"), mk("bob", "person")
	aliceSeat, err := s.AddMembership(ctx, alice.ID, tn.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	bobSeat, err := s.AddMembership(ctx, bob.ID, tn.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddSponsoredAuthenticator(ctx, SponsoredCredential{
		IdentityID: bob.ID, TenantID: tn.ID, SponsorID: aliceSeat.ID,
		Kind: "api_key", Material: "cross-" + run, KeyPrefix: "sk_test", Label: "x", Caps: []string{"read"},
	}); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("a key of bob on alice's seat: %v, want ErrSponsorRefused", err)
	}

	got, err := s.AddSponsoredAuthenticator(ctx, SponsoredCredential{
		IdentityID: alice.ID, TenantID: tn.ID, SponsorID: aliceSeat.ID,
		Kind: "api_key", Material: "own-" + run, KeyPrefix: "sk_test", Label: "x", Caps: []string{"read"},
	})
	if err != nil || got.IdentityID != alice.ID {
		t.Fatalf("alice's own key: %+v %v", got, err)
	}

	if bobSeat.ID == "" {
		t.Fatal("bob has no seat")
	}
}

// A cycle written before this release still ends. Each seat in the cycle
// is retired, and the call returns.
func TestACycleOfOldSeatsEnds(t *testing.T) {
	s := pgStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "cycle-"+run, "Cycle", nil)
	if err != nil {
		t.Fatal(err)
	}

	person, err := s.CreateIdentity(ctx, "person-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, person.ID, tn.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, name := range []string{"a", "b", "c"} {
		id, err := s.CreateIdentity(ctx, name+"-"+run, "agent", nil)
		if err != nil {
			t.Fatal(err)
		}

		var seat string
		if err := s.db.QueryRowContext(ctx,
			`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin) VALUES ($1, $2, false) RETURNING id`,
			id.ID, tn.ID).Scan(&seat); err != nil {
			t.Fatal(err)
		}

		ids = append(ids, seat)
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO statefs_authenticator (identity_id, kind, material, caps) VALUES ($1, 'api_key', $2, 'read')`,
			id.ID, "cycle-"+name+"-"+run); err != nil {
			t.Fatal(err)
		}
	}

	// a stands behind b, b behind c, c behind a.
	for i, seat := range ids {
		next := ids[(i+1)%len(ids)]
		if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, seat, next); err != nil {
			t.Fatal(err)
		}
	}

	// Removal walks the cycle while the seat is still live. The walk must
	// stop when it returns to that seat.
	ok, err := s.RemoveMembership(ctx, tn.ID, "a-"+run)
	if err != nil || !ok {
		t.Fatalf("remove the cycle: ok %v err %v", ok, err)
	}

	var aSeats, aKeys int
	if err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT count(*) FROM statefs_membership m JOIN statefs_identity i ON i.id = m.identity_id WHERE i.username = $1 AND m.tenant_id = $2),
		        (SELECT count(*) FROM statefs_authenticator a JOIN statefs_identity i ON i.id = a.identity_id WHERE i.username = $1)`,
		"a-"+run, tn.ID).Scan(&aSeats, &aKeys); err != nil || aSeats != 0 || aKeys != 0 {
		t.Fatalf("the removed seat: seats %d keys %d err %v", aSeats, aKeys, err)
	}

	for _, name := range []string{"b", "c"} {
		var retired bool
		var keys int
		if err := s.db.QueryRowContext(ctx,
			`SELECT m.retired_at IS NOT NULL,
			        (SELECT count(*) FROM statefs_authenticator a WHERE a.identity_id = m.identity_id)
			   FROM statefs_membership m
			   JOIN statefs_identity i ON i.id = m.identity_id
			  WHERE i.username = $1 AND m.tenant_id = $2`, name+"-"+run, tn.ID).Scan(&retired, &keys); err != nil || !retired || keys != 0 {
			t.Fatalf("seat %s: retired %v keys %d err %v", name, retired, keys, err)
		}
	}
}

// The sweep of an expired identity ends the seats below it, the same way
// a departure does.
func TestAnExpiredIdentityEndsTheSeatsBelowIt(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "sweep-"+run, "Sweep", nil)
	if err != nil {
		t.Fatal(err)
	}

	host, err := s.CreateIdentity(ctx, "host-"+run, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	var hostSeat string
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin) VALUES ($1, $2, true) RETURNING id`,
		host.ID, tn.ID).Scan(&hostSeat); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_identity SET expires_at = now() - interval '1 hour' WHERE id = $1`, host.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, material, caps) VALUES ($1, 'api_key', $2, 'read')`,
		host.ID, "host-"+run); err != nil {
		t.Fatal(err)
	}

	child, err := s.CreateIdentity(ctx, "child-"+run, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, sponsor_id) VALUES ($1, $2, false, $3)`,
		child.ID, tn.ID, hostSeat); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, material, caps) VALUES ($1, 'api_key', $2, 'read')`,
		child.ID, "child-"+run); err != nil {
		t.Fatal(err)
	}

	n, err := s.RetireExpiredIdentities(ctx)
	if err != nil || n < 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}

	retired := func(name string) bool {
		t.Helper()
		var gone bool
		var keys int
		if err := s.db.QueryRowContext(ctx,
			`SELECT m.retired_at IS NOT NULL,
			        (SELECT count(*) FROM statefs_authenticator a WHERE a.identity_id = m.identity_id)
			   FROM statefs_membership m
			   JOIN statefs_identity i ON i.id = m.identity_id
			  WHERE i.username = $1 AND m.tenant_id = $2`, name, tn.ID).Scan(&gone, &keys); err != nil {
			t.Fatal(err)
		}

		if keys != 0 {
			t.Fatalf("%s still has %d keys", name, keys)
		}

		return gone
	}

	if !retired("host-" + run) {
		t.Fatal("the expired identity's seat stays live")
	}

	if !retired("child-" + run) {
		t.Fatal("a seat below the expired identity stays live")
	}
}

// A renewal between the candidate list and the identity lock keeps the
// agent. The sweep reads the expiry again under the lock.
func TestARenewalBeforeTheLockKeepsTheAgent(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "renew-"+run, "Renew", nil)
	if err != nil {
		t.Fatal(err)
	}

	host := expiredAgent(t, s, ctx, tn.ID, "host-"+run, true)
	child := seatBelow(t, s, ctx, tn.ID, "child-"+run, host.seat)

	expiredIdentityBefore = func(id string) error {
		if id == host.id {
			s.TouchIdentityExpiry(ctx, id)
		}

		return nil
	}
	t.Cleanup(func() { expiredIdentityBefore = nil })

	if _, err := s.RetireExpiredIdentities(ctx); err != nil {
		t.Fatal(err)
	}

	if !seatLive(t, s, ctx, tn.ID, "host-"+run) || !seatLive(t, s, ctx, tn.ID, "child-"+run) {
		t.Fatal("a renewal retired the agent")
	}

	if keysOf(t, s, ctx, host.id) == 0 || keysOf(t, s, ctx, child) == 0 {
		t.Fatal("a renewal deleted the keys")
	}
}

// Two sweeps at the same time. The second waits, finds the keys gone,
// and returns no error.
func TestTwoSweepsAtOnce(t *testing.T) {
	s := pgStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "twice-"+run, "Twice", nil)
	if err != nil {
		t.Fatal(err)
	}

	host := expiredAgent(t, s, ctx, tn.ID, "host-"+run, false)
	seatBelow(t, s, ctx, tn.ID, "child-"+run, host.seat)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, err := s.RetireExpiredIdentities(ctx)
			errs <- err
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if seatLive(t, s, ctx, tn.ID, "host-"+run) || seatLive(t, s, ctx, tn.ID, "child-"+run) {
		t.Fatal("the sweep left a seat live")
	}

	if keysOf(t, s, ctx, host.id) != 0 {
		t.Fatal("the sweep left a key")
	}
}

// An error at one identity is logged. The sweep retires the next one.
func TestAnErrorAtOneIdentityDoesNotStopTheSweep(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "oneerr-"+run, "One", nil)
	if err != nil {
		t.Fatal(err)
	}

	bad := expiredAgent(t, s, ctx, tn.ID, "bad-"+run, false)
	good := expiredAgent(t, s, ctx, tn.ID, "good-"+run, false)

	expiredIdentityBefore = func(id string) error {
		if id == bad.id {
			return errors.New("stopped")
		}

		return nil
	}
	t.Cleanup(func() { expiredIdentityBefore = nil })

	if _, err := s.RetireExpiredIdentities(ctx); err != nil {
		t.Fatal(err)
	}

	if !seatLive(t, s, ctx, tn.ID, "bad-"+run) || keysOf(t, s, ctx, bad.id) == 0 {
		t.Fatal("the failed identity was retired")
	}

	if seatLive(t, s, ctx, tn.ID, "good-"+run) || keysOf(t, s, ctx, good.id) != 0 {
		t.Fatal("the next identity was not retired")
	}
}

type expiredSeat struct {
	id, seat string
}

func expiredAgent(t *testing.T, s *Store, ctx context.Context, tenant, name string, idle bool) expiredSeat {
	t.Helper()
	id, err := s.CreateIdentity(ctx, name, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	var seat string
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin) VALUES ($1, $2, true) RETURNING id`,
		id.ID, tenant).Scan(&seat); err != nil {
		t.Fatal(err)
	}

	q := `UPDATE statefs_identity SET expires_at = now() - interval '1 hour' WHERE id = $1`
	if idle {
		q = `UPDATE statefs_identity SET expires_at = now() - interval '1 hour', idle_secs = 3600 WHERE id = $1`
	}

	if _, err := s.db.ExecContext(ctx, q, id.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, material, caps) VALUES ($1, 'api_key', $2, 'read')`,
		id.ID, name); err != nil {
		t.Fatal(err)
	}

	return expiredSeat{id: id.ID, seat: seat}
}

func seatBelow(t *testing.T, s *Store, ctx context.Context, tenant, name, sponsor string) string {
	t.Helper()
	id, err := s.CreateIdentity(ctx, name, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, sponsor_id) VALUES ($1, $2, false, $3)`,
		id.ID, tenant, sponsor); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, material, caps) VALUES ($1, 'api_key', $2, 'read')`,
		id.ID, name); err != nil {
		t.Fatal(err)
	}

	return id.ID
}

func seatLive(t *testing.T, s *Store, ctx context.Context, tenant, name string) bool {
	t.Helper()
	var live bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT m.retired_at IS NULL
		   FROM statefs_membership m
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE i.username = $1 AND m.tenant_id = $2`, name, tenant).Scan(&live); err != nil {
		t.Fatal(err)
	}

	return live
}

func keysOf(t *testing.T, s *Store, ctx context.Context, identityID string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_authenticator WHERE identity_id = $1`, identityID).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}
