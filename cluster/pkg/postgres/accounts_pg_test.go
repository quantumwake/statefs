package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// RFC-0031's store oracles, against the compose Postgres (or TEST_PG_DSN).

func accountMaterial(run, who string) string {
	return auth.BindingMaterial(map[string]string{"iss": "https://idp.test/" + run, "account": who})
}

func hashOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func mustAccount(t *testing.T, s *Store, run, who string) Identity {
	t.Helper()
	id, _, err := s.EnsureAccount(context.Background(), accountMaterial(run, who), []string{"acct-" + who + "-" + run}, "account test")
	if err != nil {
		t.Fatalf("ensure account %s: %v", who, err)
	}

	return id
}

// TestAccountEnsureOnceUnderConcurrency: sixteen racing first calls leave
// exactly one identity and one binding, and every caller gets it.
func TestAccountEnsureOnceUnderConcurrency(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	material := accountMaterial(run, "ana")

	const racers = 16
	ids := make([]string, racers)
	created := make([]bool, racers)
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, c, err := s.EnsureAccount(ctx, material, []string{"acct-ana-" + run, "acct-ana-" + run + "-b"}, "account test")
			ids[i], created[i], errs[i] = id.ID, c, err
		}(i)
	}

	wg.Wait()
	made := 0
	for i := range racers {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}

		if ids[i] != ids[0] {
			t.Fatalf("racer %d got identity %s, racer 0 got %s", i, ids[i], ids[0])
		}

		if created[i] {
			made++
		}
	}

	if made != 1 {
		t.Fatalf("%d racers report creating the account, want 1", made)
	}

	var bindings int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_authenticator WHERE material = $1`, material).Scan(&bindings); err != nil || bindings != 1 {
		t.Fatalf("bindings %d (err %v), want 1", bindings, err)
	}
}

// TestAccountTenantQuotaRaceStore: eight racing creates under a quota of
// three create exactly three tenants.
func TestAccountTenantQuotaRaceStore(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	acct := mustAccount(t, s, run, "quota")

	const racers = 8
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.CreateAccountTenant(ctx, acct.ID, fmt.Sprintf("q%d-%s", i, run), "q", 3)
		}(i)
	}

	wg.Wait()
	ok, quota := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrTenantQuota):
			quota++
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}

	if ok != 3 || quota != racers-3 {
		t.Fatalf("created %d, quota-refused %d; want 3 and %d", ok, quota, racers-3)
	}

	used, err := s.TenantsCreatedByAccount(ctx, acct.ID)
	if err != nil || used != 3 {
		t.Fatalf("used %d (err %v), want 3", used, err)
	}

	tenants, err := s.AccountTenants(ctx, acct.ID)
	if err != nil || len(tenants) != 3 {
		t.Fatalf("account tenants %v (err %v)", tenants, err)
	}

	for _, tn := range tenants {
		if !tn.IsAdmin || !tn.CreatedByMe {
			t.Fatalf("a created tenant is not admin+created_by_me: %+v", tn)
		}
	}

	// A taken slug is a conflict, not a quota burn.
	other := mustAccount(t, s, run, "other")
	if _, err := s.CreateAccountTenant(ctx, other.ID, tenants[0].Slug, "dup", 3); !errors.Is(err, ErrConflict) {
		t.Fatalf("a taken slug answered %v, want ErrConflict", err)
	}
}

// TestPersonInvitationStore walks redemption: email binding, counted
// uses under a race, the other tenant's id, already-member, re-seat.
func TestPersonInvitationStore(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner := mustAccount(t, s, run, "owner")
	acme, err := s.CreateAccountTenant(ctx, owner.ID, "acme-"+run, "Acme", 3)
	if err != nil {
		t.Fatalf("acme: %v", err)
	}

	globex, err := s.CreateAccountTenant(ctx, owner.ID, "globex-"+run, "Globex", 3)
	if err != nil {
		t.Fatalf("globex: %v", err)
	}

	week := time.Now().Add(7 * 24 * time.Hour)

	// Email-bound: wrong email, unverified email → refused, no use consumed.
	bound, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf("pi_bound"+run), "ana@acme.test", false, 1, week, &owner.ID)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	ana := mustAccount(t, s, run, "ana")
	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_bound"+run), ana.ID, "eve@acme.test", true); !errors.Is(err, ErrInvitationEmail) {
		t.Fatalf("wrong email: %v", err)
	}

	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_bound"+run), ana.ID, "ana@acme.test", false); !errors.Is(err, ErrInvitationEmail) {
		t.Fatalf("unverified email: %v", err)
	}

	seat, err := s.RedeemPersonInvitation(ctx, hashOf("pi_bound"+run), ana.ID, "ANA@acme.test", true)
	if err != nil || seat.Slug != acme.Slug || seat.IsAdmin {
		t.Fatalf("right email: %+v %v", seat, err)
	}

	list, _ := s.ListPersonInvitations(ctx, acme.ID)
	if len(list) != 1 || list[0].ID != bound.ID || list[0].UsesLeft != 0 {
		t.Fatalf("after one redemption: %+v", list)
	}

	// Used up, then unknown: the same not-found.
	bob := mustAccount(t, s, run, "bob")
	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_bound"+run), bob.ID, "ana@acme.test", true); !errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("used up: %v", err)
	}

	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_nope"+run), bob.ID, "", false); !errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("unknown: %v", err)
	}

	// Counted: three uses, eight racing accounts → exactly three seats.
	if _, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf("pi_three"+run), "", false, 3, week, &owner.ID); err != nil {
		t.Fatalf("mint three: %v", err)
	}

	const racers = 8
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		who := mustAccount(t, s, run, fmt.Sprintf("racer%d", i))
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			_, errs[i] = s.RedeemPersonInvitation(ctx, hashOf("pi_three"+run), id, "", false)
		}(i, who.ID)
	}

	wg.Wait()
	seated := 0
	for _, err := range errs {
		if err == nil {
			seated++
			continue
		}

		if !errors.Is(err, ErrInvitationNotFound) {
			t.Fatalf("racer: %v", err)
		}
	}

	if seated != 3 {
		t.Fatalf("%d racers seated, want 3", seated)
	}

	// Already a member: refused, no use consumed.
	if _, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf("pi_again"+run), "", false, 1, week, &owner.ID); err != nil {
		t.Fatalf("mint again: %v", err)
	}

	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_again"+run), ana.ID, "", false); !errors.Is(err, ErrAlreadyMember) {
		t.Fatalf("already member: %v", err)
	}

	// Another tenant's id never revokes this one.
	if ok, err := s.RevokePersonInvitation(ctx, globex.ID, bound.ID); err != nil || ok {
		t.Fatalf("globex revoked acme's invitation: %v %v", ok, err)
	}

	// Leave then redeem: the retired seat comes back.
	if err := s.LeaveAccountTenant(ctx, ana.ID, acme.Slug); err != nil {
		t.Fatalf("ana leaves: %v", err)
	}

	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_again"+run), ana.ID, "", false); err != nil {
		t.Fatalf("re-seat after leaving: %v", err)
	}

	// The last admin cannot leave; nobody leaves a tenant they are not in.
	if err := s.LeaveAccountTenant(ctx, owner.ID, acme.Slug); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last admin: %v", err)
	}

	if err := s.LeaveAccountTenant(ctx, bob.ID, acme.Slug); !errors.Is(err, ErrNotMember) {
		t.Fatalf("not a member: %v", err)
	}

	if err := s.LeaveAccountTenant(ctx, bob.ID, "no-such-"+run); !errors.Is(err, ErrNotMember) {
		t.Fatalf("no such tenant: %v", err)
	}
}

// TestPersonInvitationNeverSeatsAnApplicationTenant: an invitation row in
// a tenant an application created (written directly: the route refuses
// to mint one) redeems as not found.
func TestPersonInvitationNeverSeatsAnApplicationTenant(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	host, err := s.CreateTenant(ctx, "host-"+run, "host", nil)
	if err != nil {
		t.Fatalf("host: %v", err)
	}

	app := mustAccount(t, s, run, "app")
	seat, err := s.AddMembership(ctx, app.ID, host.ID, false, nil)
	if err != nil {
		t.Fatalf("seat: %v", err)
	}

	appTenant, err := s.CreateTenant(ctx, "apptenant-"+run, "app tenant", &seat.ID)
	if err != nil {
		t.Fatalf("app tenant: %v", err)
	}

	if _, err := s.CreatePersonInvitation(ctx, appTenant.ID, hashOf("pi_app"+run), "", true, 1, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatalf("mint: %v", err)
	}

	who := mustAccount(t, s, run, "who")
	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_app"+run), who.ID, "", false); !errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("an application tenant seated an account: %v", err)
	}

	// An account seated in an application's tenant
	// (by that application) cannot "leave" it through the account route;
	// the answer is the not-a-member one. _cluster likewise.
	if _, err := s.AddMembership(ctx, who.ID, appTenant.ID, false, nil); err != nil {
		t.Fatal(err)
	}

	if err := s.LeaveAccountTenant(ctx, who.ID, appTenant.Slug); !errors.Is(err, ErrNotMember) {
		t.Fatalf("left an application's tenant: %v", err)
	}

	if err := s.LeaveAccountTenant(ctx, who.ID, ClusterTenantSlug); !errors.Is(err, ErrNotMember) {
		t.Fatalf("left _cluster: %v", err)
	}
}

// Follow-up: an invitation a SEAT minted is dead once
// its creator's identity is gone (created_by SET NULL), even a member
// one; an operator-minted member invitation (no creator) still works.
func TestPersonInvitationDeletedCreatorIsDead(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner := mustAccount(t, s, run, "owner")
	acme, err := s.CreateAccountTenant(ctx, owner.ID, "acme-"+run, "Acme", 3)
	if err != nil {
		t.Fatal(err)
	}

	minter := mustAccount(t, s, run, "minter")
	if _, err := s.AddMembership(ctx, minter.ID, acme.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	week := time.Now().Add(7 * 24 * time.Hour)
	if _, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf("pi_seat"+run), "", false, 1, week, &minter.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf("pi_op"+run), "", false, 1, week, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM statefs_identity WHERE id = $1`, minter.ID); err != nil {
		t.Fatal(err)
	}

	who := mustAccount(t, s, run, "who")
	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_seat"+run), who.ID, "", false); !errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("a deleted seat's invitation redeemed: %v", err)
	}

	if _, err := s.RedeemPersonInvitation(ctx, hashOf("pi_op"+run), who.ID, "", false); err != nil {
		t.Fatalf("the operator's member invitation: %v", err)
	}
}

// TestPersonInvitationCreatesAccountOnlyWhenItRedeems (invite-only
// sign-up): every refusal (unknown, expired, revoked, used up, a minter
// who is no longer a live admin, an email the token does not prove)
// leaves NO identity and NO binding behind; a valid invitation creates
// the account and its seat together, and consumes one use. A second
// call for the same person is ErrConflict (the account exists now), and
// creates nothing more.
func TestPersonInvitationCreatesAccountOnlyWhenItRedeems(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner := mustAccount(t, s, run, "owner")
	acme, err := s.CreateAccountTenant(ctx, owner.ID, "acme-"+run, "Acme", 3)
	if err != nil {
		t.Fatal(err)
	}

	week := time.Now().Add(7 * 24 * time.Hour)
	mint := func(raw, email string, uses int, by *string) PersonInvitation {
		t.Helper()
		p, err := s.CreatePersonInvitation(ctx, acme.ID, hashOf(raw+run), email, false, uses, week, by)
		if err != nil {
			t.Fatalf("mint %s: %v", raw, err)
		}

		return p
	}

	expired := mint("pi_expired", "", 1, &owner.ID)
	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_person_invitation SET expires_at = now() - interval '1 minute' WHERE id = $1`, expired.ID); err != nil {
		t.Fatal(err)
	}

	revoked := mint("pi_revoked", "", 1, &owner.ID)
	if ok, err := s.RevokePersonInvitation(ctx, acme.ID, revoked.ID); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}

	spent := mint("pi_spent", "", 1, &owner.ID)
	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_person_invitation SET uses_left = 0 WHERE id = $1`, spent.ID); err != nil {
		t.Fatal(err)
	}

	demoted := mustAccount(t, s, run, "demoted")
	if _, err := s.AddMembership(ctx, demoted.ID, acme.ID, false, nil); err != nil {
		t.Fatal(err)
	}

	mint("pi_dead_minter", "", 1, &demoted.ID)
	bound := mint("pi_bound", "zed@acme.test", 1, &owner.ID)
	good := mint("pi_good", "", 2, &owner.ID)

	material := accountMaterial(run, "zed")
	zed := NewAccount{Material: material, Usernames: []string{"acct-zed-" + run}, Label: "account test"}
	noAccount := func(what string) {
		t.Helper()
		if _, ok, err := s.AccountByMaterial(ctx, material); err != nil || ok {
			t.Fatalf("%s: an account exists (%v %v)", what, ok, err)
		}

		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_identity WHERE username = $1`, "acct-zed-"+run).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d identities named acct-zed (%v)", what, n, err)
		}
	}

	for _, c := range []struct {
		raw, email string
		verified   bool
		want       error
	}{
		{"pi_nope", "", false, ErrInvitationNotFound},
		{"pi_expired", "", false, ErrInvitationNotFound},
		{"pi_revoked", "", false, ErrInvitationNotFound},
		{"pi_spent", "", false, ErrInvitationNotFound},
		{"pi_dead_minter", "", false, ErrInvitationNotFound},
		{"pi_bound", "eve@acme.test", true, ErrInvitationEmail},
		{"pi_bound", "zed@acme.test", false, ErrInvitationEmail},
	} {
		if _, _, err := s.RedeemPersonInvitationAsNewAccount(ctx, hashOf(c.raw+run), zed, c.email, c.verified); !errors.Is(err, c.want) {
			t.Fatalf("%s (%s, verified %v): %v, want %v", c.raw, c.email, c.verified, err, c.want)
		}

		noAccount(c.raw)
	}

	list, err := s.ListPersonInvitations(ctx, acme.ID)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range list {
		if p.ID == bound.ID && p.UsesLeft != 1 {
			t.Fatalf("a refused email-bound redemption consumed a use: %d left", p.UsesLeft)
		}
	}

	id, seat, err := s.RedeemPersonInvitationAsNewAccount(ctx, hashOf("pi_good"+run), zed, "", false)
	if err != nil || id.Username != "acct-zed-"+run || seat.Slug != "acme-"+run || seat.IsAdmin {
		t.Fatalf("a good invitation: %+v %+v %v", id, seat, err)
	}

	tenants, err := s.AccountTenants(ctx, id.ID)
	if err != nil || len(tenants) != 1 || tenants[0].Slug != "acme-"+run {
		t.Fatalf("the new account's seats: %v %v", tenants, err)
	}

	// The account exists now: a second "new account" redemption conflicts
	// and leaves the second use alone.
	if _, _, err := s.RedeemPersonInvitationAsNewAccount(ctx, hashOf("pi_good"+run), zed, "", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second new-account redemption for the same person: %v, want ErrConflict", err)
	}

	list, _ = s.ListPersonInvitations(ctx, acme.ID)
	for _, p := range list {
		if p.ID == good.ID && p.UsesLeft != 1 {
			t.Fatalf("the good invitation has %d uses left, want 1", p.UsesLeft)
		}
	}
}

// TestTheLastAdministratorStays: the last live administrator cannot
// give up that role. An administrator agent the leaver sponsors does
// not count as one who remains, because the leave retires that agent.
// A sponsored person with no sponsor_signin does count: the leave does
// not retire them, and the gate still lets them sign in.
func TestTheLastAdministratorStays(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner := mustAccount(t, s, run, "owner")
	acme, err := s.CreateAccountTenant(ctx, owner.ID, "acme-"+run, "Acme", 3)
	if err != nil {
		t.Fatalf("acme: %v", err)
	}

	if _, err := s.SetMembershipAdmin(ctx, acme.ID, owner.Username, false); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("sole admin demoted: %v, want ErrLastAdmin", err)
	}

	ownerSeat, ok, err := s.MembershipOf(ctx, owner.ID, acme.ID)
	if err != nil || !ok || !ownerSeat.IsAdmin || ownerSeat.RetiredAt != nil {
		t.Fatalf("owner after a refused demotion: %+v %v %v", ownerSeat, ok, err)
	}

	agent, err := s.CreateIdentity(ctx, "agent-"+run, "agent", &owner.ID)
	if err != nil {
		t.Fatalf("agent: %v", err)
	}

	agentSeat, err := s.AddMembership(ctx, agent.ID, acme.ID, true, &owner.ID)
	if err != nil {
		t.Fatalf("agent seat: %v", err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, ownerSeat.ID, agentSeat.ID); err != nil {
		t.Fatalf("sponsor the agent: %v", err)
	}

	if err := s.LeaveAccountTenant(ctx, owner.ID, acme.Slug); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("leave with only a sponsored administrator agent: %v, want ErrLastAdmin", err)
	}

	ownerSeat, ok, err = s.MembershipOf(ctx, owner.ID, acme.ID)
	if err != nil || !ok || !ownerSeat.IsAdmin || ownerSeat.RetiredAt != nil {
		t.Fatalf("owner after a refused leave: %+v %v %v", ownerSeat, ok, err)
	}

	agentSeat, ok, err = s.MembershipOf(ctx, agent.ID, acme.ID)
	if err != nil || !ok || !agentSeat.IsAdmin || agentSeat.RetiredAt != nil {
		t.Fatalf("agent after a refused leave: %+v %v %v", agentSeat, ok, err)
	}

	person, err := s.CreateIdentity(ctx, "person-"+run, "person", &owner.ID)
	if err != nil {
		t.Fatalf("person: %v", err)
	}

	personSeat, err := s.AddMembership(ctx, person.ID, acme.ID, true, &owner.ID)
	if err != nil {
		t.Fatalf("person seat: %v", err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, ownerSeat.ID, personSeat.ID); err != nil {
		t.Fatalf("sponsor the person: %v", err)
	}

	if err := s.LeaveAccountTenant(ctx, owner.ID, acme.Slug); err != nil {
		t.Fatalf("leave when a sponsored person is an administrator: %v", err)
	}

	ownerSeat, ok, err = s.MembershipOf(ctx, owner.ID, acme.ID)
	if err != nil || !ok || ownerSeat.RetiredAt == nil {
		t.Fatalf("owner after leaving: %+v %v %v", ownerSeat, ok, err)
	}

	agentSeat, ok, err = s.MembershipOf(ctx, agent.ID, acme.ID)
	if err != nil || !ok || agentSeat.RetiredAt == nil {
		t.Fatalf("sponsored agent after the leave: %+v %v %v", agentSeat, ok, err)
	}

	personSeat, ok, err = s.MembershipOf(ctx, person.ID, acme.ID)
	if err != nil || !ok || !personSeat.IsAdmin || personSeat.RetiredAt != nil {
		t.Fatalf("sponsored person after the leave: %+v %v %v", personSeat, ok, err)
	}

	if _, err := s.SetMembershipAdmin(ctx, acme.ID, person.Username, false); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last remaining admin demoted: %v, want ErrLastAdmin", err)
	}
}

// TestASponsorSignInPersonDoesNotCount: a person can hold sponsor_signin.
// The doors that set it refuse a person, and the column does not. The
// gate refuses any such seat once its sponsor is gone, and the leave
// does not retire a person, so that person is not an administrator who
// remains. The same person with the flag clear does count.
func TestASponsorSignInPersonDoesNotCount(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner := mustAccount(t, s, run, "owner")
	acme, err := s.CreateAccountTenant(ctx, owner.ID, "sign-"+run, "Sign", 3)
	if err != nil {
		t.Fatal(err)
	}

	ownerSeat, ok, err := s.MembershipOf(ctx, owner.ID, acme.ID)
	if err != nil || !ok {
		t.Fatalf("owner seat: %+v %v %v", ownerSeat, ok, err)
	}

	person, err := s.CreateIdentity(ctx, "pat-"+run, "person", &owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	personSeat, err := s.AddMembership(ctx, person.ID, acme.ID, true, &owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_membership SET sponsor_id = $1, sponsor_signin = true WHERE id = $2`,
		ownerSeat.ID, personSeat.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.LeaveAccountTenant(ctx, owner.ID, acme.Slug); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("leave when the other administrator cannot sign in: %v, want ErrLastAdmin", err)
	}

	ownerSeat, ok, err = s.MembershipOf(ctx, owner.ID, acme.ID)
	if err != nil || !ok || !ownerSeat.IsAdmin || ownerSeat.RetiredAt != nil {
		t.Fatalf("owner after the refused leave: %+v %v %v", ownerSeat, ok, err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_signin = false WHERE id = $1`, personSeat.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.LeaveAccountTenant(ctx, owner.ID, acme.Slug); err != nil {
		t.Fatalf("leave when that person can sign in: %v", err)
	}
}

// TestRemovalOfTheLastAdministrator: removal and disable use the same
// count as leave. A demotion does not retire sponsored agents, so an
// administrator agent still counts there.
func TestRemovalOfTheLastAdministrator(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	owner, err := s.CreateIdentity(ctx, "owner-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	acme, err := s.CreateTenant(ctx, "rm-"+run, "Rm", nil)
	if err != nil {
		t.Fatal(err)
	}

	ownerSeat, err := s.AddMembership(ctx, owner.ID, acme.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.RemoveMembership(ctx, acme.ID, owner.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("remove the only administrator: %v, want ErrLastAdmin", err)
	}

	if _, err := s.DisableJWTMembership(ctx, acme.ID, owner.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disable the only administrator: %v, want ErrLastAdmin", err)
	}

	agent, err := s.CreateIdentity(ctx, "agent-"+run, "agent", &owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	agentSeat, err := s.AddMembership(ctx, agent.ID, acme.ID, true, &owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, ownerSeat.ID, agentSeat.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.RemoveMembership(ctx, acme.ID, owner.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("remove an administrator whose sponsored agent would be retired: %v, want ErrLastAdmin", err)
	}

	if _, err := s.SetMembershipAdmin(ctx, acme.ID, owner.Username, false); err != nil {
		t.Fatalf("demotion while that agent remains able to sign in: %v", err)
	}

	agentSeat, ok, err := s.MembershipOf(ctx, agent.ID, acme.ID)
	if err != nil || !ok || !agentSeat.IsAdmin || agentSeat.RetiredAt != nil {
		t.Fatalf("agent after the demotion: %+v %v %v", agentSeat, ok, err)
	}

	if _, err := s.SetMembershipAdmin(ctx, acme.ID, owner.Username, true); err != nil {
		t.Fatal(err)
	}

	person, err := s.CreateIdentity(ctx, "person-"+run, "person", &owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, person.ID, acme.ID, true, &owner.ID); err != nil {
		t.Fatal(err)
	}

	if removed, err := s.RemoveMembership(ctx, acme.ID, owner.Username); err != nil || !removed {
		t.Fatalf("remove an administrator while another remains: %v %v", removed, err)
	}

	agentSeat, ok, err = s.MembershipOf(ctx, agent.ID, acme.ID)
	if err != nil || !ok || agentSeat.RetiredAt == nil {
		t.Fatalf("sponsored agent after the removal: %+v %v %v", agentSeat, ok, err)
	}

	if _, err := s.RemoveMembership(ctx, acme.ID, person.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("remove the last remaining administrator: %v, want ErrLastAdmin", err)
	}

	other, err := s.CreateIdentity(ctx, "other-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, other.ID, acme.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	if disabled, err := s.DisableJWTMembership(ctx, acme.ID, person.Username); err != nil || !disabled {
		t.Fatalf("disable an administrator while another remains: %v %v", disabled, err)
	}

	personSeat, ok, err := s.MembershipOf(ctx, person.ID, acme.ID)
	if err != nil || !ok || personSeat.RetiredAt == nil {
		t.Fatalf("disabled administrator: %+v %v %v", personSeat, ok, err)
	}
}

// TestLeaveAndDemotionAtOnce: a leave and a demotion of the only two
// administrators cannot both pass. The tenant lock makes one of them
// see the other as already gone.
func TestLeaveAndDemotionAtOnce(t *testing.T) {
	s := pgStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	a := mustAccount(t, s, run, "a")
	b := mustAccount(t, s, run, "b")
	acme, err := s.CreateAccountTenant(ctx, a.ID, "race-"+run, "Race", 3)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, b.ID, acme.ID, true, &a.ID); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var leaveErr, demoteErr error
	go func() {
		defer wg.Done()
		<-start
		leaveErr = s.LeaveAccountTenant(ctx, a.ID, acme.Slug)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, demoteErr = s.SetMembershipAdmin(ctx, acme.ID, b.Username, false)
	}()
	close(start)
	wg.Wait()

	refused := 0
	for _, err := range []error{leaveErr, demoteErr} {
		switch {
		case err == nil:
		case errors.Is(err, ErrLastAdmin):
			refused++
		default:
			t.Fatalf("leave %v, demotion %v", leaveErr, demoteErr)
		}
	}

	if refused != 1 {
		t.Fatalf("leave %v, demotion %v; want exactly one ErrLastAdmin", leaveErr, demoteErr)
	}

	var live int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_membership WHERE tenant_id = $1 AND is_admin AND retired_at IS NULL`,
		acme.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}

	if live != 1 {
		t.Fatalf("%d live administrators remain, want 1", live)
	}
}
