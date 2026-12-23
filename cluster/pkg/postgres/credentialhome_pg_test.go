package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

// homeRig builds identities whose seats and credentials have chosen ages,
// so each proof of a credential's home can be staged row by row. An age is
// in minutes before one fixed instant, so two equal ages are the same time.
type homeRig struct {
	t    *testing.T
	s    *Store
	run  string
	n    int
	base time.Time
}

func newHomeRig(t *testing.T) *homeRig {
	t.Helper()
	now := time.Now()
	return &homeRig{t: t, s: pgOwnStore(t), run: now.Format("150405000000"), base: now.Truncate(time.Microsecond)}
}

// at is the time of an age.
func (r *homeRig) at(age float64) time.Time {
	return r.base.Add(-time.Duration(age * float64(time.Minute)))
}

func (r *homeRig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.s.db.ExecContext(context.Background(), q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

func (r *homeRig) tenant(slug string) Tenant {
	r.t.Helper()
	tn, err := r.s.CreateTenant(context.Background(), slug+"-"+r.run, slug, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	return tn
}

// identity makes a person whose row is age minutes old.
func (r *homeRig) identity(age float64) Identity {
	r.t.Helper()
	r.n++
	id, err := r.s.CreateIdentity(context.Background(), fmt.Sprintf("home-%s-%d", r.run, r.n), "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.exec(`UPDATE statefs_identity SET created_at = $2 WHERE id = $1`, id.ID, r.at(age))
	return id
}

// seat seats id in tenantID; the row is age minutes old.
func (r *homeRig) seat(id Identity, tenantID string, age float64) {
	r.t.Helper()
	m, err := r.s.AddMembership(context.Background(), id.ID, tenantID, false, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	r.exec(`UPDATE statefs_membership SET created_at = $2 WHERE id = $1`, m.ID, r.at(age))
}

// key adds an API key and a public key, age minutes old, stamped with
// stamp (nil = made before the stamp existed), and answers the API key's
// material and row id.
func (r *homeRig) key(id Identity, stamp *string, age float64) (material, credID string) {
	r.t.Helper()
	r.n++
	material = fmt.Sprintf("material-%s-%d", r.run, r.n)
	for _, kind := range []string{"public_key", "api_key"} {
		a, err := r.s.AddAuthenticator(context.Background(), id.ID, kind, "", material, "", "k", []string{"read"}, stamp, nil, nil)
		if err != nil {
			r.t.Fatal(err)
		}

		r.exec(`UPDATE statefs_authenticator SET created_at = $2 WHERE id = $1`, a.ID, r.at(age))
		credID = a.ID
	}

	return material, credID
}

// password sets id's password the way a build that predates the stamp
// does: no tenant and no stamp.
func (r *homeRig) password(id Identity, age float64) {
	r.t.Helper()
	r.exec(`INSERT INTO statefs_authenticator (identity_id, kind, material, caps, created_at)
	        VALUES ($1, 'password', 'hash-old', 'read,write,manage', $2)
	        ON CONFLICT (identity_id) WHERE kind = 'password' DO UPDATE SET material = 'hash-replaced'`, id.ID, r.at(age))
}

// homes answers the home the three readers give: the password's ("-" when
// there is none), and the keys'. The two key readers must agree.
func (r *homeRig) homes(id Identity, material string) (password, key string) {
	r.t.Helper()
	ctx := context.Background()
	p, ok, err := r.s.PasswordOf(ctx, id.Username)
	if err != nil {
		r.t.Fatal(err)
	}

	password = p.HomeTenantID
	if !ok {
		password = "-"
	}

	if material == "" {
		return password, "-"
	}

	m, ok, err := r.s.IdentityByAPIKeyHash(ctx, material)
	if err != nil || !ok {
		r.t.Fatalf("api key: %v %v", ok, err)
	}

	_, keys, err := r.s.PublicKeysOf(ctx, id.Username)
	if err != nil {
		r.t.Fatal(err)
	}

	for _, k := range keys {
		if k.Material == material && k.HomeTenantID != m.HomeTenantID {
			r.t.Fatalf("the public key's home %q is not the API key's %q", k.HomeTenantID, m.HomeTenantID)
		}
	}

	return password, m.HomeTenantID
}

// TestCredentialHome walks each proof of a home on the real SQL: the stamp,
// and for a row with no stamp the identity's seats.
func TestCredentialHome(t *testing.T) {
	r := newHomeRig(t)
	a, b := r.tenant("a"), r.tenant("b")
	cluster, _, err := r.s.TenantBySlug(context.Background(), ClusterTenantSlug)
	if err != nil {
		t.Fatal(err)
	}

	// ages are minutes: 100 is the birth of the identity.
	type seat struct {
		tenant string
		age    float64
	}
	cases := []struct {
		name  string
		seats []seat
		stamp *string
		age   float64 // of the credentials
		want  string
		// wantPassword is the unstamped password's home when it differs.
		wantPassword string
	}{
		{name: "stamped, one seat", seats: []seat{{a.ID, 100}}, stamp: &a.ID, age: 50, want: a.ID},
		{name: "stamped in the second tenant", seats: []seat{{a.ID, 100}, {b.ID, 60}}, stamp: &b.ID, age: 50, want: b.ID, wantPassword: "none"},
		{name: "no stamp, one seat since birth", seats: []seat{{a.ID, 100}}, age: 50, want: a.ID},
		{name: "no stamp, the only seat one minute after the identity", seats: []seat{{a.ID, 99}}, age: 50, want: a.ID},
		{name: "no stamp, the only seat more than one minute after the identity", seats: []seat{{a.ID, 98.99}}, age: 50, want: "none"},
		{name: "no stamp, made before the second seat", seats: []seat{{a.ID, 100}, {b.ID, 40}}, age: 50, want: a.ID, wantPassword: "none"},
		{name: "no stamp, made at the instant of the second seat", seats: []seat{{a.ID, 100}, {b.ID, 50}}, age: 50, want: "none"},
		{name: "no stamp, made after the second seat", seats: []seat{{a.ID, 100}, {b.ID, 60}}, age: 50, want: "none"},
		{name: "no stamp, two seats at birth, made before both", seats: []seat{{a.ID, 100}, {b.ID, 99}}, age: 101, want: a.ID, wantPassword: "none"},
		{name: "no stamp, the only seat came later than the identity", seats: []seat{{b.ID, 60}}, age: 100, want: "none"},
		{name: "no stamp, no seat", age: 50, want: "none"},
		{name: "no stamp, first seat in _cluster", seats: []seat{{cluster.ID, 100}}, age: 50, want: "none", wantPassword: cluster.ID},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r.t = t
			id := r.identity(100)
			for _, s := range c.seats {
				r.seat(id, s.tenant, s.age)
			}

			material, _ := r.key(id, c.stamp, c.age)
			r.password(id, c.age)

			if c.wantPassword == "" {
				c.wantPassword = c.want
			}

			password, key := r.homes(id, material)
			if key != empty(c.want) {
				t.Errorf("key's home = %q, want %q", key, c.want)
			}

			if password != empty(c.wantPassword) {
				t.Errorf("password's home = %q, want %q", password, c.wantPassword)
			}
		})
	}
}

// empty turns the table's "none" into the reader's answer for no home.
func empty(s string) string {
	if s == "none" {
		return ""
	}

	return s
}

// TestARetiredSeatStillProvesAHome: retiring keeps the row, so what the
// seats prove does not change: neither the first seat's proof, nor the doubt
// a second seat brings, for a password also when that seat is younger.
func TestARetiredSeatStillProvesAHome(t *testing.T) {
	r := newHomeRig(t)
	a, b := r.tenant("a"), r.tenant("b")

	sure := r.identity(100)
	r.seat(sure, a.ID, 100)
	r.password(sure, 50)

	doubt := r.identity(100)
	r.seat(doubt, a.ID, 100)
	r.seat(doubt, b.ID, 40)
	r.password(doubt, 50)

	r.exec(`UPDATE statefs_membership SET retired_at = now() WHERE identity_id = $1`, sure.ID)
	r.exec(`UPDATE statefs_membership SET retired_at = now() WHERE identity_id = $1 AND tenant_id = $2`, doubt.ID, b.ID)

	if got, _ := r.homes(sure, ""); got != a.ID {
		t.Errorf("home after the first seat is retired = %q, want %q", got, a.ID)
	}

	if got, _ := r.homes(doubt, ""); got != "" {
		t.Errorf("home while a retired second seat exists = %q, want none", got)
	}
}

// TestPasswordHomeFollowsTheTenantItIsSetIn: SetPassword stamps the tenant
// and who set it, a later one moves it, and a password that a build without
// the stamp replaces in place loses the stamp instead of keeping a stale one.
func TestPasswordHomeFollowsTheTenantItIsSetIn(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	a, b := r.tenant("a"), r.tenant("b")
	id := r.identity(100)
	r.seat(id, a.ID, 100)
	r.seat(id, b.ID, 60)

	set := func(hash, tenantID string, by *string) {
		t.Helper()
		if err := r.s.SetPassword(ctx, id.ID, hash, tenantID, by); err != nil {
			t.Fatal(err)
		}

		got, ok, err := r.s.PasswordOf(ctx, id.Username)
		if err != nil || !ok || got.Hash != hash || got.HomeTenantID != tenantID || got.Identity.ID != id.ID || got.AuthenticatorID == "" {
			t.Fatalf("after set in %s: %+v %v %v", tenantID, got, ok, err)
		}

		list, err := r.s.ListAuthenticators(ctx, id.ID)
		if err != nil || len(list) != 1 || list[0].MintedInTenantID == nil || *list[0].MintedInTenantID != tenantID {
			t.Fatalf("listing after set in %s: %+v %v", tenantID, list, err)
		}

		if (by == nil) != (list[0].CreatedBy == nil) {
			t.Fatalf("created_by = %v, want %v", list[0].CreatedBy, by)
		}
	}

	set("h1", a.ID, nil)
	set("h2", b.ID, &id.ID)
	set("h3", a.ID, nil)
	set("h4", b.ID, &id.ID)

	// The older build's statement: the material changes, the stamp stays.
	r.password(id, 0)
	if got, _ := r.homes(id, ""); got != "" {
		t.Fatalf("home after an unstamped replacement = %q, want none: the identity has two seats", got)
	}

	if _, ok, err := r.s.PasswordOf(ctx, "nobody-"+r.run); ok || err != nil {
		t.Fatalf("an unknown username: %v %v", ok, err)
	}
}

// TestRemovedSeatSettlesUnstampedCredentials: what an unstamped credential
// proves must not change when a seat goes. The one with a home is stamped,
// the one with none is deleted, and an identity provider binding and other
// identities are not touched.
func TestRemovedSeatSettlesUnstampedCredentials(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"remove the member", "delete the tenant"} {
		t.Run(how, func(t *testing.T) {
			r := newHomeRig(t)
			a, b := r.tenant("a"), r.tenant("b")
			drop := func(slug, tenantID, username string) {
				t.Helper()
				ok, err := r.s.RemoveMembership(ctx, tenantID, username)
				if how == "delete the tenant" {
					ok, err = r.s.DeleteTenant(ctx, slug)
				}

				if err != nil || !ok {
					t.Fatalf("%s: %v %v", how, ok, err)
				}
			}

			id := r.identity(100)
			r.seat(id, a.ID, 100)
			r.seat(id, b.ID, 60)
			early, _ := r.key(id, nil, 80)
			late, _ := r.key(id, nil, 50)
			r.password(id, 90)

			// A password with no stamp and one seat, in the tenant that stays.
			sole := r.identity(100)
			r.seat(sole, a.ID, 100)
			r.password(sole, 90)
			if _, err := r.s.AddAuthenticator(ctx, id.ID, "jwt_claims", "", "claims-"+id.ID, "", "", nil, nil, nil, nil); err != nil {
				t.Fatal(err)
			}

			other := r.identity(100)
			r.seat(other, a.ID, 100)
			others, _ := r.key(other, nil, 50)

			// A second member of b, with a key that has no known home. It is
			// settled when b goes, and left alone when only id leaves b.
			second := r.identity(100)
			r.seat(second, a.ID, 100)
			r.seat(second, b.ID, 60)
			r.key(second, nil, 50)

			drop(b.Slug, b.ID, id.Username)

			wantSecond := 1
			if how == "delete the tenant" {
				wantSecond = 0
			}

			if n := r.count(second, "api_key"); n != wantSecond {
				t.Fatalf("the second member has %d keys, want %d", n, wantSecond)
			}

			if _, found, err := r.s.IdentityByAPIKeyHash(ctx, late); found || err != nil {
				t.Fatalf("a key with no known home is left (%v %v)", found, err)
			}

			// The password had no home while there were two seats, so it does
			// not get one now.
			if password, key := r.homes(id, early); password != "-" || key != a.ID {
				t.Fatalf("homes after the second seat went: password %q, key %q, want no password and %q", password, key, a.ID)
			}

			if _, key := r.homes(other, others); key != a.ID {
				t.Fatalf("another member's key: home %q, want %q", key, a.ID)
			}

			if n := r.count(id, "jwt_claims"); n != 1 {
				t.Fatalf("%d identity provider bindings left, want 1", n)
			}

			drop(a.Slug, a.ID, id.Username)
			if n := r.count(id, "api_key") + r.count(id, "public_key"); n != 0 {
				t.Fatalf("%d keys outlive the seat they were made in", n)
			}

			// The password goes with a deleted tenant. After a removal it
			// stays, and it still belongs to the same tenant alone.
			want := 0
			if how == "remove the member" {
				drop(a.Slug, a.ID, sole.Username)
				want = 1
			}

			if n := r.count(sole, "password"); n != want {
				t.Fatalf("%d passwords left, want %d", n, want)
			}

			if want == 0 {
				return
			}

			r.seat(sole, b.ID, 0)
			if password, _ := r.homes(sole, ""); password != a.ID {
				t.Fatalf("home of the settled password after a new seat = %q, want %q", password, a.ID)
			}
		})
	}
}

// TestANewSeatKeepsThePasswordHome: an identity with one seat and a password
// with no stamp gets a second seat, by each statement that seats an identity
// that exists. The password still signs in where it did, and its home is on
// record. A password with no home gets none from the new seat, and a refused
// seat writes nothing.
func TestANewSeatKeepsThePasswordHome(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	a, b := r.tenant("a"), r.tenant("b")
	member := func() Identity {
		id := r.identity(100)
		r.seat(id, a.ID, 100)
		r.password(id, 90)
		return id
	}

	invite := func(id Identity) (string, error) {
		hash := "invite-" + id.ID
		_, err := r.s.CreatePersonInvitation(ctx, b.ID, hash, "", false, 1, time.Now().Add(time.Hour), nil)
		return hash, err
	}

	for name, seat := range map[string]func(id Identity) error{
		"by an administrator": func(id Identity) error {
			_, err := r.s.AddMembership(ctx, id.ID, b.ID, false, nil)
			return err
		},
		"by the account's own new tenant": func(id Identity) error {
			_, err := r.s.CreateAccountTenant(ctx, id.ID, "own-"+id.Username, "own", 3)
			return err
		},
		"by an invitation": func(id Identity) error {
			hash, err := invite(id)
			if err != nil {
				return err
			}

			_, err = r.s.RedeemPersonInvitation(ctx, hash, id.ID, "", false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			id := member()
			if err := seat(id); err != nil {
				t.Fatal(err)
			}

			if ms, err := r.s.MembershipsOf(ctx, id.ID); err != nil || len(ms) != 2 {
				t.Fatalf("%d seats, %v; want 2", len(ms), err)
			}

			if password, _ := r.homes(id, ""); password != a.ID {
				t.Fatalf("home after the second seat = %q, want %q", password, a.ID)
			}
		})
	}

	// Another member's password is not touched, and a key is not stamped.
	other := member()
	id := member()
	_, keyID := r.key(id, nil, 80)
	r.seat(id, b.ID, 0)
	var stamped int
	if err := r.s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_authenticator
	    WHERE minted_in_tenant_id IS NOT NULL AND (id = $1 OR identity_id = $2)`, keyID, other.ID).Scan(&stamped); err != nil || stamped != 0 {
		t.Fatalf("%d rows stamped beside the member's password (%v)", stamped, err)
	}

	// No home before, none after.
	late := r.identity(100)
	r.seat(late, a.ID, 50)
	r.password(late, 90)
	r.seat(late, b.ID, 0)
	if password, _ := r.homes(late, ""); password != "" {
		t.Fatalf("a new seat gave the home %q to a password that had none", password)
	}

	// A seat that is refused leaves the password as it was.
	again := member()
	if _, err := r.s.AddMembership(ctx, again.ID, a.ID, false, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second seat in one tenant: %v, want ErrConflict", err)
	}

	if err := r.s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_authenticator
	    WHERE identity_id = $1 AND minted_in_tenant_id IS NOT NULL`, again.ID).Scan(&stamped); err != nil || stamped != 0 {
		t.Fatalf("a refused seat stamped %d rows (%v)", stamped, err)
	}
}

func (r *homeRig) count(id Identity, kind string) int {
	r.t.Helper()
	var n int
	if err := r.s.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM statefs_authenticator WHERE identity_id = $1 AND kind = $2`, id.ID, kind).Scan(&n); err != nil {
		r.t.Fatal(err)
	}

	return n
}

// TestAPersonSeatedAgainKeepsThePassword: removal ends the keys made here,
// not the password; a new seat in the same tenant opens to it again.
func TestAPersonSeatedAgainKeepsThePassword(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	a := r.tenant("a")
	id := r.identity(100)
	r.seat(id, a.ID, 100)
	if err := r.s.SetPassword(ctx, id.ID, "h", a.ID, nil); err != nil {
		t.Fatal(err)
	}

	if ok, err := r.s.RemoveMembership(ctx, a.ID, id.Username); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}

	r.seat(id, a.ID, 0)
	if got, _ := r.homes(id, ""); got != a.ID {
		t.Fatalf("home after a new seat in the same tenant = %q, want %q", got, a.ID)
	}

	if ok, err := r.s.DisableJWTMembership(ctx, a.ID, id.Username); err != nil || !ok {
		t.Fatalf("disable: %v %v", ok, err)
	}

	if n := r.count(id, "password"); n != 1 {
		t.Fatalf("%d passwords after a disable, want 1", n)
	}
}

// TestCredentialHomeStoreFailures: each new statement's failure reaches the
// caller, and a failed settle keeps the seat and the tenant.
func TestCredentialHomeStoreFailures(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	a := r.tenant("a")
	id := r.identity(100)
	r.seat(id, a.ID, 100)
	r.password(id, 50)

	tx, err := r.s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	_ = tx.Rollback()
	if err := settleUnstamped(ctx, tx, a.ID, ""); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("settle on a closed transaction: %v", err)
	}

	r.exec(`ALTER TABLE statefs_authenticator RENAME COLUMN password_stamp TO password_stamp_gone`)
	if ok, err := r.s.RemoveMembership(ctx, a.ID, id.Username); ok || err == nil {
		t.Fatalf("remove with a failing settle: %v %v", ok, err)
	}

	if ok, err := r.s.DeleteTenant(ctx, a.Slug); ok || err == nil {
		t.Fatalf("tenant delete with a failing settle: %v %v", ok, err)
	}

	b := r.tenant("b")
	if _, err := r.s.AddMembership(ctx, id.ID, b.ID, false, nil); err == nil {
		t.Fatal("a new seat: no error")
	}

	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err := r.s.AddMembership(stopped, id.ID, b.ID, false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a new seat for a caller that is gone: %v", err)
	}

	if _, err := r.s.CreateAccountTenant(ctx, id.ID, "own-"+r.run, "own", 3); err == nil {
		t.Fatal("an account's new tenant: no error")
	}

	if _, err := r.s.CreatePersonInvitation(ctx, b.ID, "invite-"+r.run, "", false, 1, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.RedeemPersonInvitation(ctx, "invite-"+r.run, id.ID, "", false); err == nil {
		t.Fatal("an invitation: no error")
	}

	if err := r.s.SetPassword(ctx, id.ID, "h", a.ID, nil); err == nil {
		t.Fatal("set password: no error")
	}

	if _, _, err := r.s.PasswordOf(ctx, id.Username); err == nil {
		t.Fatal("password lookup: no error")
	}

	if _, _, err := r.s.PublicKeysOf(ctx, id.Username); err == nil {
		t.Fatal("public keys: no error")
	}

	if _, _, err := r.s.IdentityByAPIKeyHash(ctx, "x"); err == nil {
		t.Fatal("api key lookup: no error")
	}

	r.exec(`ALTER TABLE statefs_authenticator RENAME COLUMN password_stamp_gone TO password_stamp`)
	if ms, err := r.s.MembershipsOf(ctx, id.ID); err != nil || len(ms) != 1 {
		t.Fatalf("the seat after a failed removal: %d %v", len(ms), err)
	}
}
