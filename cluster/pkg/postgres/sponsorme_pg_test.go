package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// The route seats an agent or a service with the caller as sponsor.
// The seat ends when that sponsor leaves. A person cannot be sponsored.
// A sponsor seat in another tenant, or a retired one, is refused.

func TestASponsoredSeatEndsWhenItsSponsorLeaves(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "spme-"+run, "Sponsor", nil)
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

	if _, err := s.AddMembership(ctx, bob.ID, tn.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	agent, err := s.AddSponsoredMembership(ctx, mk("scout", "agent").ID, tn.ID, false, &alice.ID, aliceSeat.ID, false)
	if err != nil {
		t.Fatal(err)
	}

	service, err := s.AddSponsoredMembership(ctx, mk("mail", "service").ID, tn.ID, false, &alice.ID, aliceSeat.ID, true)
	if err != nil {
		t.Fatal(err)
	}

	plain, err := s.AddMembership(ctx, mk("other", "agent").ID, tn.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	if agent.SponsorUsername != alice.Username || agent.SponsorSignIn || agent.SponsorID == nil || *agent.SponsorID != aliceSeat.ID {
		t.Fatalf("the agent: %+v, want alice and no sign-in rule", agent)
	}

	if service.SponsorUsername != alice.Username || !service.SponsorSignIn {
		t.Fatalf("the service: %+v, want alice and the sign-in rule", service)
	}

	if err := s.LeaveAccountTenant(ctx, alice.ID, tn.Slug); err != nil {
		t.Fatal(err)
	}

	retired := func(id string, want bool) {
		t.Helper()
		m, ok, err := s.MembershipOf(ctx, id, tn.ID)
		if err != nil || !ok || (m.RetiredAt != nil) != want {
			t.Fatalf("seat %s: %+v ok %v err %v, retired %v", id, m, ok, err, want)
		}
	}

	retired(agent.IdentityID, true)
	retired(service.IdentityID, true)
	retired(plain.IdentityID, false)
	retired(bob.ID, false)
	retired(alice.ID, true)
}

func TestAddSponsoredMembershipRefusesTheWrongSeat(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	here, err := s.CreateTenant(ctx, "sph-"+run, "Here", nil)
	if err != nil {
		t.Fatal(err)
	}

	there, err := s.CreateTenant(ctx, "spt-"+run, "There", nil)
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

	admin := mk("admin", "person")
	seat, err := s.AddMembership(ctx, admin.ID, here.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	other := mk("other", "person")
	otherSeat, err := s.AddMembership(ctx, other.ID, there.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	person := mk("pat", "person")
	if _, err := s.AddSponsoredMembership(ctx, person.ID, here.ID, false, &admin.ID, seat.ID, false); !errors.Is(err, ErrSponsoredKind) {
		t.Fatalf("a person: %v, want ErrSponsoredKind", err)
	}

	agent := mk("scout", "agent")
	if _, err := s.AddSponsoredMembership(ctx, agent.ID, here.ID, false, &admin.ID, otherSeat.ID, false); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("a sponsor in another tenant: %v, want ErrSponsorRefused", err)
	}

	if _, err := s.AddSponsoredMembership(ctx, agent.ID, here.ID, false, &admin.ID, "", false); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("no sponsor: %v, want ErrSponsorRefused", err)
	}

	gone := mk("gone", "person")
	goneSeat, err := s.AddMembership(ctx, gone.ID, here.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	if ok, err := s.RetireMembership(ctx, here.ID, gone.Username); err != nil || !ok {
		t.Fatalf("retire the sponsor: %v %v", ok, err)
	}

	if _, err := s.AddSponsoredMembership(ctx, agent.ID, here.ID, false, &admin.ID, goneSeat.ID, true); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("a retired sponsor: %v, want ErrSponsorRefused", err)
	}

	seated, err := s.AddSponsoredMembership(ctx, agent.ID, here.ID, false, &admin.ID, seat.ID, false)
	if err != nil || seated.SponsorUsername != admin.Username {
		t.Fatalf("a live sponsor: %+v %v", seated, err)
	}
}
