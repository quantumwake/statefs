// actas_test.go — store-level oracles for RFC-0019 amendment §17 (D-A12):
// the act_as grant lives on the SEAT (statefs_membership.act_as), read
// fresh on every membershipSelect, and a minted token's act_membership_id
// rides alongside it in statefs_token_issue / LiveSessions. Run against
// the REAL schema (the api-package fake only mirrors these rules) — see
// pgStore: skips when no test Postgres is reachable.
package postgres

import (
	"context"
	"testing"
	"time"
)

// TestMembershipActAsDefaultsFalseAndIsSettable: a freshly seated
// membership carries act_as=false (I: seating an application never hands
// it the grant), SetMembershipActAs flips it on and off, and every
// membershipSelect-backed read (MembershipByID, MembershipOf,
// MembershipsOf, ListMemberships) agrees — there is exactly one query
// builder for a membership row, so a column missing from it would read
// false down every path at once rather than just one.
func TestMembershipActAsDefaultsFalseAndIsSettable(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	cluster, ok, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil || !ok {
		t.Fatalf("resolve _cluster tenant: %v, %v", ok, err)
	}

	app, err := s.CreateIdentity(ctx, "actas-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	seat, err := s.AddMembership(ctx, app.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	if seat.ActAs {
		t.Fatalf("a freshly seated application must default act_as=false, got true")
	}

	// MembershipByID, MembershipOf, MembershipsOf, and ListMemberships all
	// share membershipSelect (see identity.go's doc comment on it) — one
	// assertion per reader still pins that they each carry the column.
	byID, err := s.MembershipByID(ctx, seat.ID)
	if err != nil || byID.ActAs {
		t.Fatalf("MembershipByID: act_as = %v (err %v), want false", byID.ActAs, err)
	}

	of, ok, err := s.MembershipOf(ctx, app.ID, cluster.ID)
	if err != nil || !ok || of.ActAs {
		t.Fatalf("MembershipOf: act_as = %v (ok %v, err %v), want false", of.ActAs, ok, err)
	}

	list, err := s.ListMemberships(ctx, cluster.ID)
	if err != nil {
		t.Fatalf("ListMemberships: %v", err)
	}

	found := false
	for _, m := range list {
		if m.ID == seat.ID {
			found = true
			if m.ActAs {
				t.Fatalf("ListMemberships: act_as = true before any grant, want false")
			}
		}
	}

	if !found {
		t.Fatalf("ListMemberships did not carry the freshly seated application")
	}

	// A nonexistent seat: ok=false, mirroring SetMembershipAdmin's shape.
	allowed, err := s.SetMembershipActAs(ctx, cluster.ID, "actas-no-such-user-"+run, true)
	if err != nil || allowed {
		t.Fatalf("SetMembershipActAs on an unknown seat: allowed=%v, err=%v, want false, nil", allowed, err)
	}

	// Turn the grant ON: every reader agrees, freshly read (never cached
	// off a stale row or a claim).
	allowed, err = s.SetMembershipActAs(ctx, cluster.ID, app.Username, true)
	if err != nil || !allowed {
		t.Fatalf("SetMembershipActAs(true): allowed=%v, err=%v", allowed, err)
	}

	byID, err = s.MembershipByID(ctx, seat.ID)
	if err != nil || !byID.ActAs {
		t.Fatalf("MembershipByID after grant: act_as = %v (err %v), want true", byID.ActAs, err)
	}

	byIdentity, err := s.MembershipsOf(ctx, app.ID)
	if err != nil || len(byIdentity) != 1 || !byIdentity[0].ActAs {
		t.Fatalf("MembershipsOf after grant: %+v, err %v, want one row with act_as=true", byIdentity, err)
	}

	// Turn it back OFF: revocation is the same door, and the flag follows
	// immediately (identity.go's exchangeActAs reads this row fresh on
	// every exchange, never off a token).
	allowed, err = s.SetMembershipActAs(ctx, cluster.ID, app.Username, false)
	if err != nil || !allowed {
		t.Fatalf("SetMembershipActAs(false): allowed=%v, err=%v", allowed, err)
	}

	of, ok, err = s.MembershipOf(ctx, app.ID, cluster.ID)
	if err != nil || !ok || of.ActAs {
		t.Fatalf("MembershipOf after revoke: act_as = %v (ok %v, err %v), want false", of.ActAs, ok, err)
	}
}

// TestRecordTokenIssueCarriesActMembership: an ordinary exchange logs a
// session with no acting application (act_membership_id NULL, act
// username ""); one minted by act_as carries the acting application's
// own _cluster membership id and username — LiveSessions answers "who
// acted, and as whom" off the row alone, no second lookup.
func TestRecordTokenIssueCarriesActMembership(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	cluster, ok, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil || !ok {
		t.Fatalf("resolve _cluster tenant: %v, %v", ok, err)
	}

	tenant, err := s.CreateTenant(ctx, "actas-tok-tenant-"+run, "actas tok", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	app, err := s.CreateIdentity(ctx, "actas-tok-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	appSeat, err := s.AddMembership(ctx, app.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	person, err := s.CreateIdentity(ctx, "actas-tok-person-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create person identity: %v", err)
	}

	personSeat, err := s.AddMembership(ctx, person.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat person: %v", err)
	}

	// Ordinary exchange: no acting application.
	ordinaryJTI := "actas-tok-ordinary-" + run
	if err := s.RecordTokenIssue(ctx, ordinaryJTI, person.ID, personSeat.ID, nil, "password", time.Now().Add(time.Hour), nil, nil); err != nil {
		t.Fatalf("record ordinary token issue: %v", err)
	}

	// act_as exchange: the application acted on the person's behalf.
	actJTI := "actas-tok-acted-" + run
	if err := s.RecordTokenIssue(ctx, actJTI, person.ID, personSeat.ID, nil, "public_key", time.Now().Add(time.Hour), &appSeat.ID, &app.Username); err != nil {
		t.Fatalf("record act_as token issue: %v", err)
	}

	sessions, err := s.LiveSessions(ctx, tenant.ID, "", 0, 0)
	if err != nil {
		t.Fatalf("live sessions: %v", err)
	}

	var ordinary, acted *sessionByJTI
	found := map[string]*sessionByJTI{}
	for i := range sessions {
		ss := sessions[i]
		found[ss.JTI] = &sessionByJTI{JTI: ss.JTI, ActMembershipID: ss.ActMembershipID, ActUsername: ss.ActUsername}
	}

	ordinary = found[ordinaryJTI]
	acted = found[actJTI]
	if ordinary == nil || acted == nil {
		t.Fatalf("expected both sessions in the live list, got %v", sessions)
	}

	if ordinary.ActMembershipID != nil || ordinary.ActUsername != "" {
		t.Fatalf("ordinary exchange must carry no actor: %+v", ordinary)
	}

	if acted.ActMembershipID == nil || *acted.ActMembershipID != appSeat.ID {
		t.Fatalf("act_as exchange act_membership_id = %v, want %s", acted.ActMembershipID, appSeat.ID)
	}

	if acted.ActUsername != app.Username {
		t.Fatalf("act_as exchange act username = %q, want %q", acted.ActUsername, app.Username)
	}

	// I-A12.5: purge the application's seat, which is the F6 second step
	// an operator takes once a revoked application's tenants are gone.
	// The FK is ON DELETE SET NULL so the audit ROW survives — but the id
	// it pointed at does not, and the id was the only thing naming who
	// acted until act_username was stored beside it. This is the moment
	// the question "who acted on this customer's data?" is most likely to
	// be asked, so it is the moment the row has to answer.
	if retired, err := s.RetireMembership(ctx, cluster.ID, app.Username); err != nil || !retired {
		t.Fatalf("revoke the application seat: %v, %v", retired, err)
	}

	purged, err := s.PurgeMembership(ctx, cluster.ID, app.Username)
	if err != nil || !purged {
		t.Fatalf("purge the application seat: %v, %v", purged, err)
	}

	after, err := s.LiveSessions(ctx, tenant.ID, "", 0, 0)
	if err != nil {
		t.Fatalf("live sessions after the purge: %v", err)
	}

	var survived *Session
	for i := range after {
		if after[i].JTI == actJTI {
			survived = &after[i]
		}
	}

	if survived == nil {
		t.Fatal("the act_as session row did not survive purging the application's seat")
	}

	if survived.ActMembershipID != nil {
		t.Fatalf("act_membership_id = %v after the purge, want NULL (the seat is gone)", survived.ActMembershipID)
	}

	if survived.ActUsername != app.Username {
		t.Fatalf("act username = %q after the purge, want %q — the audit row must still name who acted",
			survived.ActUsername, app.Username)
	}
}

// sessionByJTI is TestRecordTokenIssueCarriesActMembership's own small
// projection — the test only needs three fields per row.
type sessionByJTI struct {
	JTI             string
	ActMembershipID *string
	ActUsername     string
}
