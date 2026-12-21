package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lib/pq"
)

// Each path and each departure run in both orders.
// A sponsor's seat is read under a lock when an agent is seated.
// The path is refused when the departure commits first.
// When the path commits first, the departure still finishes, and no live
// seat keeps a sponsor that is retired, missing, or itself sponsored.

const sponsorPauseKey int64 = 83421001

func TestSponsorPathsAndDepartures(t *testing.T) {
	s := pgStore(t)
	paths := []string{"seat", "enroll", "redeem-enroll", "invite", "redeem-invite", "key"}
	departures := []string{"leave", "retire", "disable", "remove", "delete-identity", "delete-tenant"}
	var n int
	for _, order := range []string{"departure-first", "path-first"} {
		for _, path := range paths {
			for _, departure := range departures {
				n++
				order, path, departure, n := order, path, departure, n
				t.Run(order+"/"+path+"/"+departure, func(t *testing.T) {
					runSponsorOrder(t, s, order, path, departure, n)
				})
			}
		}
	}
}

type sponsorRace struct {
	t           *testing.T
	s           *Store
	ctx         context.Context
	order       string
	path        string
	departure   string
	tag         string
	tenant      Tenant
	alice       Identity
	seat        Membership
	bob         Membership
	agent       Identity
	pauseInv    string
	useHash     string
	pathHash    string
	child       string
	keyMat      string
	advisoryPid int
}

func runSponsorOrder(t *testing.T, s *Store, order, path, departure string, n int) {
	t.Helper()
	ctx := context.Background()
	r := &sponsorRace{
		t: t, s: s, ctx: ctx, order: order, path: path, departure: departure,
		tag: fmt.Sprintf("%d-%d", time.Now().UnixNano(), n),
	}
	r.setup()
	if order == "path-first" {
		r.pathFirst()
		return
	}

	r.departureFirst()
}

func (r *sponsorRace) setup() {
	r.t.Helper()
	var err error
	r.tenant, err = r.s.CreateTenant(r.ctx, "sp-"+r.tag, "Sponsor", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.alice, err = r.s.CreateIdentity(r.ctx, "alice-"+r.tag, "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.seat, err = r.s.AddMembership(r.ctx, r.alice.ID, r.tenant.ID, true, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	bob, err := r.s.CreateIdentity(r.ctx, "bob-"+r.tag, "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.bob, err = r.s.AddMembership(r.ctx, bob.ID, r.tenant.ID, true, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.pauseInv = r.mintInvitation("pause-" + r.tag)
	switch r.path {
	case "seat", "enroll":
		r.agent, err = r.s.CreateIdentity(r.ctx, "agent-"+r.tag, "agent", nil)
		if err != nil {
			r.t.Fatal(err)
		}
	case "redeem-enroll":
		r.agent, err = r.s.CreateIdentity(r.ctx, "agent-"+r.tag, "agent", nil)
		if err != nil {
			r.t.Fatal(err)
		}

		if _, err = r.s.AddMembership(r.ctx, r.agent.ID, r.tenant.ID, false, nil); err != nil {
			r.t.Fatal(err)
		}

		r.pathHash = hashOf("en-use-" + r.tag)
		if err = r.s.CreateSponsoredEnrollmentToken(r.ctx, r.pathHash, r.agent.ID, r.tenant.ID, r.alice.ID, r.seat.ID, []string{"read"}, time.Now().Add(time.Hour), ""); err != nil {
			r.t.Fatal(err)
		}
	case "redeem-invite":
		r.useHash = r.mintInvitation("use-" + r.tag)
		r.child = "bot-" + r.tag
	case "invite":
		r.pathHash = hashOf("inv-path-" + r.tag)
	case "key":
		r.keyMat = "mat-" + r.tag
	default:
		r.t.Fatalf("unknown path %s", r.path)
	}
}

func (r *sponsorRace) mintInvitation(raw string) string {
	r.t.Helper()
	inv, err := r.s.CreateInvitation(r.ctx, hashOf(raw), Invitation{
		TenantID: r.tenant.ID, Kind: "agent", Caps: []string{"read"}, NamePrefix: "bot",
		UsesLeft: 1, SponsorID: &r.seat.ID, SponsorAccess: "own", CreatedBy: &r.alice.ID,
		ExpiresAt: time.Now().Add(time.Hour), SponsorSignIn: true,
	})
	if err != nil {
		r.t.Fatal(err)
	}

	return inv.ID
}

func (r *sponsorRace) runPath() error {
	switch r.path {
	case "seat":
		_, err := r.s.AddSponsoredMembership(r.ctx, r.agent.ID, r.tenant.ID, false, &r.alice.ID, r.seat.ID, false)
		return err
	case "enroll":
		r.pathHash = hashOf("en-path-" + r.tag)
		return r.s.CreateSponsoredEnrollmentToken(r.ctx, r.pathHash, r.agent.ID, r.tenant.ID, r.alice.ID, r.seat.ID, []string{"read"}, time.Now().Add(time.Hour), "")
	case "redeem-enroll":
		_, _, _, ok, err := r.s.ConsumeEnrollmentToken(r.ctx, r.pathHash)
		if err != nil {
			return err
		}

		if r.order == "path-first" && !ok {
			return errors.New("the enrollment token was refused")
		}

		if r.order == "departure-first" && ok {
			return errors.New("the enrollment token was accepted")
		}

		if r.order == "departure-first" {
			return ErrSponsorRefused
		}

		return nil
	case "invite":
		_, err := r.s.CreateInvitation(r.ctx, r.pathHash, Invitation{
			TenantID: r.tenant.ID, Kind: "agent", Caps: []string{"read"}, NamePrefix: "bot",
			UsesLeft: 1, SponsorID: &r.seat.ID, SponsorAccess: "own", CreatedBy: &r.alice.ID,
			ExpiresAt: time.Now().Add(time.Hour), SponsorSignIn: true,
		})
		return err
	case "redeem-invite":
		_, err := r.s.RedeemInvitation(r.ctx, Redemption{
			TokenHash: hashOf("use-" + r.tag), Username: r.child, Alg: "ed25519", Material: "key-" + r.tag, Caps: []string{"read"},
		})
		return err
	case "key":
		_, err := r.s.AddSponsoredAuthenticator(r.ctx, SponsoredCredential{
			IdentityID: r.alice.ID, TenantID: r.tenant.ID, SponsorID: r.seat.ID,
			Kind: "api_key", Material: r.keyMat, KeyPrefix: "sk_test", Label: "x", Caps: []string{"read"},
		})
		return err
	default:
		return fmt.Errorf("unknown path %s", r.path)
	}
}

func (r *sponsorRace) runDeparture() error {
	switch r.departure {
	case "leave":
		return r.s.LeaveAccountTenant(r.ctx, r.alice.ID, r.tenant.Slug)
	case "retire":
		return doneSeat(r.s.RetireMembership(r.ctx, r.tenant.ID, r.alice.Username))
	case "disable":
		return doneSeat(r.s.DisableJWTMembership(r.ctx, r.tenant.ID, r.alice.Username))
	case "remove":
		return doneSeat(r.s.RemoveMembership(r.ctx, r.tenant.ID, r.alice.Username))
	case "delete-identity":
		return doneSeat(r.s.DeleteIdentity(r.ctx, r.alice.Username))
	case "delete-tenant":
		return doneSeat(r.s.DeleteTenant(r.ctx, r.tenant.Slug))
	default:
		return fmt.Errorf("unknown departure %s", r.departure)
	}
}

func doneSeat(ok bool, err error) error {
	if err != nil {
		return err
	}

	if !ok {
		return errors.New("the departure found nothing")
	}

	return nil
}

func (r *sponsorRace) departureFirst() {
	r.t.Helper()
	tx, err := r.s.db.BeginTx(r.ctx, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(func() { _ = tx.Rollback() })
	var held string
	if r.departure == "delete-tenant" {
		err = tx.QueryRowContext(r.ctx, `SELECT id FROM statefs_membership WHERE id = $1 FOR UPDATE`, r.bob.ID).Scan(&held)
	} else {
		err = tx.QueryRowContext(r.ctx, `SELECT id FROM statefs_invitation WHERE id = $1 FOR UPDATE`, r.pauseInv).Scan(&held)
	}

	if err != nil {
		r.t.Fatal(err)
	}

	var holder int
	if err = tx.QueryRowContext(r.ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		r.t.Fatal(err)
	}

	depDone, depErr := startCall(r.runDeparture)
	depPid := waitForWaiter(r.t, r.ctx, r.s.db, holder, depDone, depErr)
	pathDone, pathErr := startCall(r.runPath)
	waitForWaiter(r.t, r.ctx, r.s.db, depPid, pathDone, pathErr)
	if err = tx.Commit(); err != nil {
		r.t.Fatal(err)
	}

	r.finish(pathDone, pathErr, depDone, depErr, true)
}

func (r *sponsorRace) pathFirst() {
	r.t.Helper()
	release := r.holdAtInsert()
	pathDone, pathErr := startCall(r.runPath)
	connPid := r.advisoryPid
	pathPid := waitForWaiter(r.t, r.ctx, r.s.db, connPid, pathDone, pathErr)
	depDone, depErr := startCall(r.runDeparture)
	waitForWaiter(r.t, r.ctx, r.s.db, pathPid, depDone, depErr)
	release()
	r.finish(pathDone, pathErr, depDone, depErr, false)
}

func (r *sponsorRace) finish(pathDone <-chan struct{}, pathErr <-chan error, depDone <-chan struct{}, depErr <-chan error, refusal bool) {
	r.t.Helper()
	perr := waitCall(r.t, pathDone, pathErr)
	derr := waitCall(r.t, depDone, depErr)
	if badLock(perr) || badLock(derr) {
		r.t.Fatalf("path %v; departure %v", perr, derr)
	}

	if derr != nil {
		r.t.Fatalf("departure: %v", derr)
	}

	if refusal {
		if !errors.Is(perr, ErrSponsorRefused) && !errors.Is(perr, ErrInvitationSpent) {
			r.t.Fatalf("path after the departure: %v", perr)
		}
	} else if perr != nil {
		r.t.Fatalf("path: %v", perr)
	}

	r.wantDepartureDone()
	r.wantNoBadSeat()
	r.wantPathEnd(refusal)
}

func (r *sponsorRace) wantDepartureDone() {
	r.t.Helper()
	switch r.departure {
	case "delete-tenant":
		var n int
		if err := r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_tenant WHERE id = $1`, r.tenant.ID).Scan(&n); err != nil || n != 0 {
			r.t.Fatalf("tenant after delete: %d %v", n, err)
		}
	case "delete-identity":
		var n int
		if err := r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_identity WHERE id = $1`, r.alice.ID).Scan(&n); err != nil || n != 0 {
			r.t.Fatalf("identity after delete: %d %v", n, err)
		}
	case "remove":
		var n int
		if err := r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_membership WHERE id = $1`, r.seat.ID).Scan(&n); err != nil || n != 0 {
			r.t.Fatalf("seat after remove: %d %v", n, err)
		}
	default:
		var retired bool
		err := r.s.db.QueryRowContext(r.ctx, `SELECT retired_at IS NOT NULL FROM statefs_membership WHERE id = $1`, r.seat.ID).Scan(&retired)
		if err != nil || !retired {
			r.t.Fatalf("sponsor seat after %s: retired %v err %v", r.departure, retired, err)
		}
	}
}

func (r *sponsorRace) wantNoBadSeat() {
	r.t.Helper()
	var n int
	err := r.s.db.QueryRowContext(r.ctx,
		`SELECT count(*) FROM statefs_membership m
		   LEFT JOIN statefs_membership sp ON sp.id = m.sponsor_id
		  WHERE m.tenant_id = $1 AND m.retired_at IS NULL AND m.sponsor_id IS NOT NULL
		    AND (sp.id IS NULL OR sp.retired_at IS NOT NULL OR sp.sponsor_id IS NOT NULL)`,
		r.tenant.ID).Scan(&n)
	if err != nil || n != 0 {
		r.t.Fatalf("live seats behind a retired, missing, or sponsored sponsor: %d %v", n, err)
	}
}

func (r *sponsorRace) wantPathEnd(refusal bool) {
	r.t.Helper()
	switch r.path {
	case "seat":
		if refusal {
			r.wantSeatCount(r.agent.ID, 0)
			return
		}

		r.wantRetiredSeat(r.agent.ID)
	case "enroll":
		r.wantTokenClosed()
	case "redeem-enroll":
		if refusal && r.departure != "delete-tenant" {
			r.wantUnsponsored(r.agent.ID)
			return
		}

		if !refusal {
			r.wantRetiredSeat(r.agent.ID)
		}
	case "invite":
		r.wantInvitationClosed(refusal)
	case "redeem-invite":
		r.wantRedeemClosed(refusal)
	case "key":
		if refusal {
			var n int
			if err := r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_authenticator WHERE material = $1`, r.keyMat).Scan(&n); err != nil || n != 0 {
				r.t.Fatalf("key after the refusal: %d %v", n, err)
			}
		}
	}
}

func (r *sponsorRace) wantSeatCount(identityID string, want int) {
	r.t.Helper()
	var n int
	err := r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`, identityID, r.tenant.ID).Scan(&n)
	if err != nil || n != want {
		r.t.Fatalf("seats for %s: %d %v, want %d", identityID, n, err, want)
	}
}

func (r *sponsorRace) wantRetiredSeat(identityID string) {
	r.t.Helper()
	var retired sql.NullBool
	err := r.s.db.QueryRowContext(r.ctx, `SELECT retired_at IS NOT NULL FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`, identityID, r.tenant.ID).Scan(&retired)
	if errors.Is(err, sql.ErrNoRows) {
		if r.departure == "delete-tenant" {
			return
		}

		r.t.Fatal("the seat row is gone")
	}

	if err != nil || !retired.Bool {
		r.t.Fatalf("the seat is still live: %v %v", retired, err)
	}
}

func (r *sponsorRace) wantUnsponsored(identityID string) {
	r.t.Helper()
	var sponsor sql.NullString
	var retired bool
	err := r.s.db.QueryRowContext(r.ctx, `SELECT sponsor_id, retired_at IS NOT NULL FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`, identityID, r.tenant.ID).Scan(&sponsor, &retired)
	if err != nil || sponsor.Valid || retired {
		r.t.Fatalf("agent seat after the refusal: sponsor %v retired %v err %v", sponsor, retired, err)
	}
}

func (r *sponsorRace) wantTokenClosed() {
	r.t.Helper()
	var sponsor sql.NullString
	err := r.s.db.QueryRowContext(r.ctx, `SELECT sponsor_id FROM statefs_enrollment_token WHERE token_hash = $1`, r.pathHash).Scan(&sponsor)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}

	if err != nil || sponsor.Valid {
		r.t.Fatalf("enrollment token after the departure: sponsor %v err %v", sponsor, err)
	}
}

func (r *sponsorRace) wantInvitationClosed(refusal bool) {
	r.t.Helper()
	var revoked sql.NullBool
	err := r.s.db.QueryRowContext(r.ctx, `SELECT revoked_at IS NOT NULL FROM statefs_invitation WHERE token_hash = $1`, r.pathHash).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}

	if refusal || err != nil || !revoked.Bool {
		r.t.Fatalf("invitation after the path: revoked %v err %v", revoked, err)
	}
}

func (r *sponsorRace) wantRedeemClosed(refusal bool) {
	r.t.Helper()
	var uses int
	err := r.s.db.QueryRowContext(r.ctx, `SELECT uses_left FROM statefs_invitation WHERE token_hash = $1`, hashOf("use-"+r.tag)).Scan(&uses)
	if errors.Is(err, sql.ErrNoRows) {
		if refusal && r.departure != "delete-tenant" && r.departure != "delete-identity" {
			r.t.Fatal("the invitation row is gone")
		}
	} else if err != nil {
		r.t.Fatal(err)
	} else if refusal && uses != 1 {
		r.t.Fatalf("invitation uses: %d, want 1", uses)
	} else if !refusal && uses != 0 {
		r.t.Fatalf("invitation uses: %d, want 0", uses)
	}

	var n int
	err = r.s.db.QueryRowContext(r.ctx, `SELECT count(*) FROM statefs_identity WHERE username = $1`, r.child).Scan(&n)
	if err != nil {
		r.t.Fatal(err)
	}

	if refusal {
		if n != 0 {
			r.t.Fatalf("redeem left an identity: %d", n)
		}

		return
	}

	if n != 1 {
		r.t.Fatalf("redeemed identity: %d", n)
	}

	var id string
	if err = r.s.db.QueryRowContext(r.ctx, `SELECT id FROM statefs_identity WHERE username = $1`, r.child).Scan(&id); err != nil {
		r.t.Fatal(err)
	}

	r.wantRetiredSeat(id)
}

// holdAtInsert pauses the path after it has taken its row locks.
// The pause is an advisory lock taken from its own connection.
func (r *sponsorRace) holdAtInsert() func() {
	r.t.Helper()
	type trig struct{ name, when, table string }
	trigs := []trig{
		{"statefs_test_pause_ms", "INSERT", "statefs_membership"},
		{"statefs_test_pause_inv", "INSERT", "statefs_invitation"},
		{"statefs_test_pause_en_ins", "INSERT", "statefs_enrollment_token"},
		{"statefs_test_pause_en_upd", "UPDATE", "statefs_enrollment_token"},
		{"statefs_test_pause_auth", "INSERT", "statefs_authenticator"},
	}
	var conn *sql.Conn
	released := false
	release := func() {
		if released {
			return
		}

		released = true
		if conn != nil {
			_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, sponsorPauseKey)
			_ = conn.Close()
		}

		for _, tr := range trigs {
			_, _ = r.s.db.ExecContext(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s`, tr.name, tr.table))
		}

		_, _ = r.s.db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS statefs_test_pause_sponsor()`)
	}
	r.t.Cleanup(release)
	if _, err := r.s.db.ExecContext(r.ctx, `
		CREATE OR REPLACE FUNCTION statefs_test_pause_sponsor() RETURNS trigger
		LANGUAGE plpgsql AS $fn$
		BEGIN
		  PERFORM pg_advisory_xact_lock(83421001);
		  RETURN NEW;
		END;
		$fn$`); err != nil {
		r.t.Fatal(err)
	}

	for _, tr := range trigs {
		if _, err := r.s.db.ExecContext(r.ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s`, tr.name, tr.table)); err != nil {
			r.t.Fatal(err)
		}

		q := fmt.Sprintf(`CREATE TRIGGER %s BEFORE %s ON %s FOR EACH ROW EXECUTE PROCEDURE statefs_test_pause_sponsor()`, tr.name, tr.when, tr.table)
		if _, err := r.s.db.ExecContext(r.ctx, q); err != nil {
			r.t.Fatal(err)
		}
	}

	var err error
	conn, err = r.s.db.Conn(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}

	if _, err = conn.ExecContext(r.ctx, `SELECT pg_advisory_lock($1)`, sponsorPauseKey); err != nil {
		r.t.Fatal(err)
	}

	if err = conn.QueryRowContext(r.ctx, `SELECT pg_backend_pid()`).Scan(&r.advisoryPid); err != nil {
		r.t.Fatal(err)
	}

	return release
}

func startCall(fn func() error) (<-chan struct{}, <-chan error) {
	done := make(chan struct{})
	got := make(chan error, 1)
	go func() {
		got <- fn()
		close(done)
	}()

	return done, got
}

func waitCall(t *testing.T, done <-chan struct{}, got <-chan error) error {
	t.Helper()
	select {
	case <-done:
		return <-got
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not finish")
	}

	return nil
}

func waitForWaiter(t *testing.T, ctx context.Context, db *sql.DB, holder int, done <-chan struct{}, got <-chan error) int {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("the call finished while %d held the lock: %v%s", holder, <-got, describeActivity(ctx, db))
		default:
		}

		var pid int
		err := db.QueryRowContext(ctx,
			`SELECT a.pid FROM pg_stat_activity a
			  WHERE a.datname = current_database()
			    AND a.wait_event_type = 'Lock'
			    AND $1 = ANY (pg_blocking_pids(a.pid))
			  ORDER BY a.pid LIMIT 1`, holder).Scan(&pid)
		if err == nil {
			return pid
		}

		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}

		if time.Now().After(deadline) {
			t.Fatalf("nothing waited on %d%s", holder, describeActivity(ctx, db))
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func badLock(err error) bool {
	if err == nil {
		return false
	}

	if isLockDeadlock(err) || isForeignKey(err) {
		return true
	}

	return false
}

func isForeignKey(err error) bool {
	var pqe *pq.Error
	return errors.As(err, &pqe) && pqe.Code == "23503"
}

// TestASponsorThatHasASponsorIsRefused refuses a sponsor that itself has
// a sponsor, on each path. A seat already written under that sponsor is
// retired when the first sponsor leaves, and so is the seat under it.
func TestASponsorThatHasASponsorIsRefused(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	tag := fmt.Sprintf("%d", time.Now().UnixNano())
	tenant, err := s.CreateTenant(ctx, "chain-"+tag, "Chain", nil)
	if err != nil {
		t.Fatal(err)
	}

	alice, err := s.CreateIdentity(ctx, "alice-"+tag, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	aliceSeat, err := s.AddMembership(ctx, alice.ID, tenant.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	bob, err := s.CreateIdentity(ctx, "bob-"+tag, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.AddMembership(ctx, bob.ID, tenant.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	agent, err := s.CreateIdentity(ctx, "agent-"+tag, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	seated, err := s.AddSponsoredMembership(ctx, agent.ID, tenant.ID, false, &alice.ID, aliceSeat.ID, false)
	if err != nil {
		t.Fatal(err)
	}

	other, err := s.CreateIdentity(ctx, "other-"+tag, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.AddSponsoredMembership(ctx, other.ID, tenant.ID, false, &agent.ID, seated.ID, false); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("new seat: %v", err)
	}

	if _, err = s.CreateInvitation(ctx, hashOf("chain-inv-refuse-"+tag), Invitation{
		TenantID: tenant.ID, Kind: "agent", Caps: []string{"read"}, NamePrefix: "bot",
		UsesLeft: 1, SponsorID: &seated.ID, SponsorAccess: "own", CreatedBy: &agent.ID,
		ExpiresAt: time.Now().Add(time.Hour), SponsorSignIn: true,
	}); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("invitation: %v", err)
	}

	if err = s.CreateSponsoredEnrollmentToken(ctx, hashOf("chain-en-refuse-"+tag), other.ID, tenant.ID, agent.ID, seated.ID, []string{"read"}, time.Now().Add(time.Hour), ""); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("enrollment: %v", err)
	}

	if _, err = s.AddSponsoredAuthenticator(ctx, SponsoredCredential{
		IdentityID: agent.ID, TenantID: tenant.ID, SponsorID: seated.ID,
		Kind: "api_key", Material: "chain-" + tag, KeyPrefix: "sk_test", Label: "x", Caps: []string{"read"},
	}); !errors.Is(err, ErrSponsorRefused) {
		t.Fatalf("key: %v", err)
	}

	grand, err := s.CreateIdentity(ctx, "grand-"+tag, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.db.ExecContext(ctx, `INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, sponsor_id) VALUES ($1, $2, false, $3)`, grand.ID, tenant.ID, seated.ID); err != nil {
		t.Fatal(err)
	}

	invHash := hashOf("chain-inv-" + tag)
	if _, err = s.db.ExecContext(ctx,
		`INSERT INTO statefs_invitation
		   (tenant_id, token_hash, kind, caps, name_prefix, uses_left, uses_total, sponsor_id, created_by, expires_at, sponsored)
		 VALUES ($1, $2, 'agent', 'read', 'g', 1, 1, $3, $4, now() + interval '1 hour', true)`,
		tenant.ID, invHash, seated.ID, agent.ID); err != nil {
		t.Fatal(err)
	}

	tokHash := hashOf("chain-tok-" + tag)
	if _, err = s.db.ExecContext(ctx,
		`INSERT INTO statefs_enrollment_token
		   (token_hash, identity_id, minted_in_tenant_id, created_by, expires_at, sponsor_id, sponsor_signin)
		 VALUES ($1, $2, $3, $4, now() + interval '1 hour', $5, true)`,
		tokHash, grand.ID, tenant.ID, agent.ID, seated.ID); err != nil {
		t.Fatal(err)
	}

	ok, err := s.RetireMembership(ctx, tenant.ID, alice.Username)
	if err != nil || !ok {
		t.Fatalf("retire: %v %v", ok, err)
	}

	for _, id := range []string{seated.ID, ""} {
		if id == "" {
			if err = s.db.QueryRowContext(ctx, `SELECT id FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2`, grand.ID, tenant.ID).Scan(&id); err != nil {
				t.Fatal(err)
			}
		}

		var retired bool
		if err = s.db.QueryRowContext(ctx, `SELECT retired_at IS NOT NULL FROM statefs_membership WHERE id = $1`, id).Scan(&retired); err != nil || !retired {
			t.Fatalf("seat %s retired %v err %v", id, retired, err)
		}
	}

	var revoked bool
	if err = s.db.QueryRowContext(ctx, `SELECT revoked_at IS NOT NULL FROM statefs_invitation WHERE token_hash = $1`, invHash).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("invitation revoked %v err %v", revoked, err)
	}

	var n int
	if err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_enrollment_token WHERE token_hash = $1`, tokHash).Scan(&n); err != nil || n != 0 {
		t.Fatalf("enrollment token: %d %v", n, err)
	}
}
