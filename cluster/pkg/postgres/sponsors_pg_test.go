package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// RFC-0031 phase 2's store oracles: when a
// sponsor goes, every path takes its agents and its unredeemed links
// with it, in one transaction; redemption refuses a link whose sponsor
// is gone or retired; a sponsored enrollment token sponsors its seat.

// sponsorFixture is one tenant with a sponsor seat (ana, admin), a second
// admin (cal), an agent ana sponsors that holds a key, a person seat ana
// "sponsors" (never retired: only agents and services are), an agent cal
// sponsors (the control), an unredeemed invitation and enrollment token
// ana minted, and an unredeemed sponsored token naming ana as sponsor.
type sponsorFixture struct {
	run                          string
	tenant                       Tenant
	ana, cal, agent, person, own Identity
	anaSeat, calSeat             Membership
	invitationHash, tokenHash    string
	sponsoredTokenHash           string
}

func newSponsorFixture(t *testing.T, s *Store, accountTenant bool) sponsorFixture {
	t.Helper()
	ctx := context.Background()
	f := sponsorFixture{run: fmt.Sprintf("%d", time.Now().UnixNano())}
	mk := func(name, kind string) Identity {
		t.Helper()
		id, err := s.CreateIdentity(ctx, name+"-"+f.run, kind, nil)
		if err != nil {
			t.Fatalf("identity %s: %v", name, err)
		}

		return id
	}

	f.ana = mk("ana", "person")
	if accountTenant {
		f.ana = mustAccount(t, s, f.run, "ana")
	}

	var err error
	if accountTenant {
		f.tenant, err = s.CreateAccountTenant(ctx, f.ana.ID, "sp-"+f.run, "Sponsors", 3)
	} else {
		f.tenant, err = s.CreateTenant(ctx, "sp-"+f.run, "Sponsors", nil)
	}

	if err != nil {
		t.Fatalf("tenant: %v", err)
	}

	seat := func(id Identity, admin bool, sponsor *Membership) Membership {
		t.Helper()
		m, found, err := s.MembershipOf(ctx, id.ID, f.tenant.ID)
		if err != nil {
			t.Fatal(err)
		}

		if !found {
			if m, err = s.AddMembership(ctx, id.ID, f.tenant.ID, admin, nil); err != nil {
				t.Fatalf("seat %s: %v", id.Username, err)
			}
		}

		if sponsor != nil {
			if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1, sponsor_signin = true WHERE id = $2`, sponsor.ID, m.ID); err != nil {
				t.Fatal(err)
			}
		}

		return m
	}

	f.cal, f.agent, f.person, f.own = mk("cal", "person"), mk("bot", "agent"), mk("pat", "person"), mk("calbot", "agent")
	f.anaSeat, f.calSeat = seat(f.ana, true, nil), seat(f.cal, true, nil)
	seat(f.agent, false, &f.anaSeat)
	seat(f.person, false, &f.anaSeat)
	seat(f.own, false, &f.calSeat)
	for _, id := range []Identity{f.agent, f.own} {
		if _, err := s.AddAuthenticator(ctx, id.ID, "public_key", "ed25519", "key-"+id.Username, "", "k", []string{"read"}, &f.tenant.ID, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	f.invitationHash = hashOf("in-" + f.run)
	if _, err := s.CreateInvitation(ctx, f.invitationHash, Invitation{TenantID: f.tenant.ID, Kind: "agent", Caps: []string{"read"},
		NamePrefix: "bot", UsesLeft: 5, SponsorID: &f.anaSeat.ID, SponsorAccess: "own", CreatedBy: &f.ana.ID,
		ExpiresAt: time.Now().Add(time.Hour), SponsorSignIn: true}); err != nil {
		t.Fatal(err)
	}

	newbie := mk("newbot", "agent")
	seat(newbie, false, nil)
	f.tokenHash, f.sponsoredTokenHash = hashOf("en-"+f.run), hashOf("en-sp-"+f.run)
	if err := s.CreateEnrollmentToken(ctx, f.tokenHash, f.person.ID, &f.tenant.ID, &f.ana.ID, []string{"read"}, time.Now().Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}

	if err := s.CreateSponsoredEnrollmentToken(ctx, f.sponsoredTokenHash, newbie.ID, f.tenant.ID, f.ana.ID, f.anaSeat.ID, []string{"read"}, time.Now().Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}

	return f
}

// mustHaveGone checks everything ana stood behind has stopped, and cal's
// agent has not.
func (f sponsorFixture) mustHaveGone(t *testing.T, s *Store, path string) {
	t.Helper()
	ctx := context.Background()
	retired := func(id Identity) bool {
		var r bool
		if err := s.db.QueryRowContext(ctx, `SELECT retired_at IS NOT NULL FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`,
			id.ID, f.tenant.ID).Scan(&r); err != nil {
			t.Fatalf("%s: seat of %s: %v", path, id.Username, err)
		}

		return r
	}
	count := func(q string, args ...any) int {
		var n int
		if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", path, err)
		}

		return n
	}

	if !retired(f.agent) {
		t.Fatalf("%s: the agent ana sponsors is still live", path)
	}

	if n := count(`SELECT count(*) FROM statefs_authenticator WHERE identity_id = $1`, f.agent.ID); n != 0 {
		t.Fatalf("%s: the retired agent still holds %d key(s)", path, n)
	}

	if retired(f.person) {
		t.Fatalf("%s: a person seat was retired; only agents and services go with their sponsor", path)
	}

	if retired(f.own) || count(`SELECT count(*) FROM statefs_authenticator WHERE identity_id = $1`, f.own.ID) != 1 {
		t.Fatalf("%s: cal's agent was touched", path)
	}

	if n := count(`SELECT count(*) FROM statefs_invitation WHERE token_hash = $1 AND revoked_at IS NULL`, f.invitationHash); n != 0 {
		t.Fatalf("%s: ana's invitation is still live", path)
	}

	if n := count(`SELECT count(*) FROM statefs_enrollment_token WHERE token_hash IN ($1, $2)`, f.tokenHash, f.sponsoredTokenHash); n != 0 {
		t.Fatalf("%s: %d of ana's unredeemed enrollment tokens survive", path, n)
	}
}

func TestSponsorDepartureRetiresAgentsOnEveryPath(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	paths := map[string]struct {
		account bool
		depart  func(f sponsorFixture) error
	}{
		"remove": {false, func(f sponsorFixture) error {
			ok, err := s.RemoveMembership(ctx, f.tenant.ID, f.ana.Username)
			return okOr(ok, err)
		}},
		"retire": {false, func(f sponsorFixture) error {
			ok, err := s.RetireMembership(ctx, f.tenant.ID, f.ana.Username)
			return okOr(ok, err)
		}},
		"disable (identity provider seat)": {false, func(f sponsorFixture) error {
			ok, err := s.DisableJWTMembership(ctx, f.tenant.ID, f.ana.Username)
			return okOr(ok, err)
		}},
		"account leave": {true, func(f sponsorFixture) error {
			return s.LeaveAccountTenant(ctx, f.ana.ID, f.tenant.Slug)
		}},
		"identity deleted": {false, func(f sponsorFixture) error {
			ok, err := s.DeleteIdentity(ctx, f.ana.Username)
			return okOr(ok, err)
		}},
	}
	for name, p := range paths {
		t.Run(name, func(t *testing.T) {
			f := newSponsorFixture(t, s, p.account)
			if err := p.depart(f); err != nil {
				t.Fatalf("%s: %v", name, err)
			}

			f.mustHaveGone(t, s, name)
		})
	}
}

func okOr(ok bool, err error) error {
	if err != nil {
		return err
	}

	if !ok {
		return errors.New("no such seat")
	}

	return nil
}

// A link whose sponsor seat is gone or retired never redeems, even when
// the revocation that should have accompanied the departure was missed
// (simulated here by un-revoking it, or by deleting the seat in SQL).
func TestRedemptionRefusesADeadSponsor(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	redeem := func(f sponsorFixture, n int) error {
		_, err := s.RedeemInvitation(ctx, Redemption{TokenHash: f.invitationHash, Username: fmt.Sprintf("bot-%s-%d", f.run, n),
			Alg: "ed25519", Material: fmt.Sprintf("redeem-%s-%d", f.run, n), Caps: []string{"read"}})
		return err
	}

	t.Run("live sponsor redeems, sponsored and gated", func(t *testing.T) {
		f := newSponsorFixture(t, s, false)
		out, err := s.RedeemInvitation(ctx, Redemption{TokenHash: f.invitationHash, Username: "bot-live-" + f.run,
			Alg: "ed25519", Material: "live-" + f.run, Caps: []string{"read"}})
		if err != nil {
			t.Fatal(err)
		}

		if out.Membership.SponsorID == nil || *out.Membership.SponsorID != f.anaSeat.ID || !out.Membership.SponsorSignIn {
			t.Fatalf("redeemed seat %+v, want sponsored by ana with the sign-in rule", out.Membership)
		}
	})

	t.Run("retired sponsor", func(t *testing.T) {
		f := newSponsorFixture(t, s, false)
		if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, f.anaSeat.ID); err != nil {
			t.Fatal(err)
		}

		if _, live, err := s.InvitationByTokenHash(ctx, f.invitationHash); err != nil || live {
			t.Fatalf("lookup of a retired sponsor's invitation: live=%v err=%v", live, err)
		}

		if err := redeem(f, 1); !errors.Is(err, ErrInvitationSpent) {
			t.Fatalf("redeemed with a retired sponsor: %v", err)
		}
	})

	t.Run("deleted sponsor, revocation missed", func(t *testing.T) {
		f := newSponsorFixture(t, s, false)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM statefs_membership WHERE id = $1`, f.anaSeat.ID); err != nil {
			t.Fatal(err)
		}

		if err := redeem(f, 2); !errors.Is(err, ErrInvitationSpent) {
			t.Fatalf("redeemed with a deleted sponsor (sponsor_id now NULL): %v", err)
		}
	})

	t.Run("an operator's unsponsored invitation still redeems", func(t *testing.T) {
		f := newSponsorFixture(t, s, false)
		hash := hashOf("op-" + f.run)
		if _, err := s.CreateInvitation(ctx, hash, Invitation{TenantID: f.tenant.ID, Kind: "agent", Caps: []string{"read"},
			NamePrefix: "op", UsesLeft: 1, SponsorAccess: "own", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}

		out, err := s.RedeemInvitation(ctx, Redemption{TokenHash: hash, Username: "op-" + f.run, Alg: "ed25519", Material: "op-" + f.run, Caps: []string{"read"}})
		if err != nil || out.Membership.SponsorID != nil || out.Membership.SponsorSignIn {
			t.Fatalf("operator invitation: %+v %v", out.Membership, err)
		}
	})
}

// A sponsored enrollment token sponsors the seat it enrolls, in the same
// transaction, and is refused (still burnt) once its sponsor is retired.
func TestSponsoredEnrollmentToken(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	f := newSponsorFixture(t, s, false)
	identityID, _, mintedIn, ok, err := s.ConsumeEnrollmentToken(ctx, f.sponsoredTokenHash)
	if err != nil || !ok || mintedIn == nil || *mintedIn != f.tenant.ID {
		t.Fatalf("consume: ok=%v err=%v", ok, err)
	}

	m, _, err := s.MembershipOf(ctx, identityID, f.tenant.ID)
	if err != nil || m.SponsorID == nil || *m.SponsorID != f.anaSeat.ID || !m.SponsorSignIn {
		t.Fatalf("enrolled seat %+v %v, want sponsored by ana with the sign-in rule", m, err)
	}

	g := newSponsorFixture(t, s, false)
	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, g.anaSeat.ID); err != nil {
		t.Fatal(err)
	}

	if _, _, _, ok, err := s.ConsumeEnrollmentToken(ctx, g.sponsoredTokenHash); err != nil || ok {
		t.Fatalf("a retired sponsor's token redeemed: ok=%v err=%v", ok, err)
	}

	var used bool
	if err := s.db.QueryRowContext(ctx, `SELECT used_at IS NOT NULL FROM statefs_enrollment_token WHERE token_hash = $1`, g.sponsoredTokenHash).Scan(&used); err != nil || !used {
		t.Fatalf("a refused enrollment token is not used up: used %v err %v", used, err)
	}
}

// SponsorStateOf reads the gate's facts; RecordSignIn and
// RecordAccountSignIn feed them.
func TestSponsorStateAndSignIn(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	f := newSponsorFixture(t, s, true)
	agentSeat, _, err := s.MembershipOf(ctx, f.agent.ID, f.tenant.ID)
	if err != nil {
		t.Fatal(err)
	}

	st, found, err := s.SponsorStateOf(ctx, agentSeat.ID)
	if err != nil || !found || !st.Required || !st.SeatLive || !st.SponsorLive || st.LastSignIn != nil {
		t.Fatalf("before any sign-in: %+v %v %v", st, found, err)
	}

	if st.Issuer != "https://idp.test/"+f.run {
		t.Fatalf("issuer %q, want the account binding's", st.Issuer)
	}

	s.RecordAccountSignIn(ctx, accountMaterial(f.run, "ana"))
	if st, _, _ = s.SponsorStateOf(ctx, agentSeat.ID); st.LastSignIn == nil || time.Since(*st.LastSignIn) > time.Minute {
		t.Fatalf("an account call recorded no sign-in: %+v", st)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_identity SET last_signin_at = now() - interval '40 days' WHERE id = $1`, f.ana.ID); err != nil {
		t.Fatal(err)
	}

	s.RecordSignIn(ctx, f.ana.ID)
	if st, _, _ = s.SponsorStateOf(ctx, agentSeat.ID); st.LastSignIn == nil || time.Since(*st.LastSignIn) > time.Minute {
		t.Fatalf("an exchange recorded no sign-in: %+v", st)
	}

	calSeat, _, _ := s.MembershipOf(ctx, f.cal.ID, f.tenant.ID)
	if st, found, _ := s.SponsorStateOf(ctx, calSeat.ID); !found || st.Required {
		t.Fatalf("an ordinary seat must not carry the rule: %+v", st)
	}

	if _, found, err := s.SponsorStateOf(ctx, "00000000-0000-4000-8000-000000000000"); err != nil || found {
		t.Fatalf("unknown seat: found=%v err=%v", found, err)
	}
}
