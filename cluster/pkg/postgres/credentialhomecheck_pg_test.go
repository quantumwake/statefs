package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
)

// checkFile is the operator's report before an upgrade: who must get a new
// way to sign in (docs/cluster/UPGRADE-CREDENTIAL-HOME.md).
const checkFile = "../../../docs/cluster/credential-home-check.sql"

func readCheck(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(checkFile)
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// between answers the part of text after one mark and before the next.
func between(t *testing.T, text, from, to string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, from)
	part, _, ok2 := strings.Cut(rest, to)
	if !ok || !ok2 {
		t.Fatalf("the check has no part from %q to %q", from, to)
	}

	return part
}

// forPsql does what psql does with the file: it takes one side of the
// \if :{?names} switch, and drops the \set line.
func forPsql(t *testing.T, text string, names bool) string {
	t.Helper()
	head, _, _ := strings.Cut(text, "\\if :{?names}\n")
	list := between(t, text, "\\if :{?names}\n", "\\else\n")
	counts := between(t, text, "\\else\n", "\\endif\n")
	_, tail, _ := strings.Cut(text, "\\endif\n")
	side := counts
	if names {
		side = list
	}

	out := strings.Replace(head+side+tail, "\\set ON_ERROR_STOP on\n", "", 1)
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, `\`) {
			t.Fatalf("a psql command that this test does not know: %s", line)
		}
	}

	return out
}

// runCheck runs the whole file, its transaction included, and answers each
// row as one line. fix edits a row's fields first.
func (r *homeRig) runCheck(text string, names bool, fix func([]string)) []string {
	r.t.Helper()
	rows, err := r.s.db.QueryContext(context.Background(), forPsql(r.t, text, names))
	if err != nil {
		r.t.Fatal(err)
	}

	defer rows.Close()
	var out []string
	for more := true; more; more = rows.NextResultSet() {
		cols, err := rows.Columns()
		if err != nil {
			r.t.Fatal(err)
		}

		for rows.Next() {
			f := make([]sql.NullString, len(cols))
			into := make([]any, len(cols))
			for i := range f {
				into[i] = &f[i]
			}

			if err := rows.Scan(into...); err != nil {
				r.t.Fatal(err)
			}

			line := make([]string, len(cols))
			for i := range f {
				line[i] = "-"
				if f[i].Valid {
					line[i] = f[i].String
				}
			}

			fix(line)
			out = append(out, strings.Join(line, " | "))
		}
	}

	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}

	return out
}

// TestCredentialHomeCheckHasTheRule: the operator's file carries the rule of
// the store word for word, so one cannot change without the other.
func TestCredentialHomeCheckHasTheRule(t *testing.T) {
	words := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	got := words(between(t, readCheck(t), "    -- rule\n", "    -- end of the rule\n"))
	if want := words(credentialHomeSQL); got != want {
		t.Errorf("the rule in %s:\n%s\nthe rule in credentialhome.go:\n%s", checkFile, got, want)
	}
}

// modelCred and modelSeat are what modelHome knows of one credential.
type modelSeat struct {
	id, tenant string
	age        float64
}

type modelCred struct {
	kind, stamp string
	stampOK     bool // a password: the stamp is of the stored password
	age         float64
	seats       []modelSeat
}

// modelHome is the rule of PERMISSIONS.md §1b written a second time, in Go,
// for an identity of age 100. "" is no home.
func modelHome(c modelCred, clusterID string) string {
	if c.stamp != "" && (c.kind != "password" || c.stampOK) {
		return c.stamp
	}

	if len(c.seats) == 0 {
		return ""
	}

	seats := slices.Clone(c.seats)
	slices.SortFunc(seats, func(x, y modelSeat) int {
		if x.age != y.age {
			return map[bool]int{true: -1, false: 1}[x.age > y.age]
		}

		return strings.Compare(x.id, y.id)
	})
	first := seats[0]
	if first.age < 99 {
		return ""
	}

	if c.kind == "password" && len(seats) > 1 {
		return ""
	}

	if c.kind != "password" && first.tenant == clusterID {
		return ""
	}

	for _, s := range seats[1:] {
		if s.age >= c.age {
			return ""
		}
	}

	return first.tenant
}

// TestCredentialHomeCheckAgreesWithTheStore: the store's rule, the check
// file and modelHome give one answer for each credential of a random world:
// every kind, stamp, age and set of seats, live and retired. Then the same
// file on the schema of the release before, which has no password_stamp.
func TestCredentialHomeCheckAgreesWithTheStore(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(20261220))
	cluster, _, err := r.s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatal(err)
	}

	tenants := []string{r.tenant("a").ID, r.tenant("b").ID, r.tenant("c").ID, cluster.ID}
	pick := func(ages ...float64) float64 { return ages[rng.Intn(len(ages))] }
	want := map[string]string{}
	unstamped := map[string]string{} // the same when no password has a stamp
	for range 260 {
		id := r.identity(100)
		var seats []modelSeat
		for _, i := range rng.Perm(len(tenants))[:rng.Intn(4)] {
			age := pick(100, 100, 99, 98.99, 60, 50, 40)
			m, err := r.s.AddMembership(ctx, id.ID, tenants[i], false, nil)
			if err != nil {
				t.Fatal(err)
			}

			r.exec(`UPDATE statefs_membership SET created_at = $2, retired_at = $3 WHERE id = $1`, m.ID, r.at(age),
				sql.NullTime{Time: r.base, Valid: rng.Intn(4) == 0})
			seats = append(seats, modelSeat{m.ID, tenants[i], age})
		}

		for _, kind := range []string{"password", "api_key", "public_key"} {
			c := modelCred{kind: kind, stampOK: rng.Intn(2) == 0, age: pick(101, 100, 60, 50, 45), seats: seats}
			if rng.Intn(3) == 0 {
				c.stamp = tenants[rng.Intn(3)]
			}

			material := kind + id.ID
			sum := sha256.Sum256([]byte(map[bool]string{true: material, false: "an earlier one"}[c.stampOK]))
			var credID string
			if err := r.s.db.QueryRowContext(ctx, `INSERT INTO statefs_authenticator (identity_id, kind, material, caps, created_at, minted_in_tenant_id, password_stamp)
			    VALUES ($1, $2, $3, 'read', $4, $5, $6) RETURNING id`, id.ID, kind, material, r.at(c.age),
				sql.NullString{String: c.stamp, Valid: c.stamp != ""}, map[bool]string{true: hex.EncodeToString(sum[:])}[kind == "password"]).Scan(&credID); err != nil {
				t.Fatal(err)
			}

			want[credID] = modelHome(c, cluster.ID)
			if c.stampOK = false; true {
				unstamped[credID] = modelHome(c, cluster.ID)
			}
		}
	}

	homes := func(q string) map[string]string {
		t.Helper()
		out := map[string]string{}
		rows, err := r.s.db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}

		defer rows.Close()
		for rows.Next() {
			var id, home string
			if err := rows.Scan(&id, &home); err != nil {
				t.Fatal(err)
			}

			out[id] = home
		}

		return out
	}
	theStore := `SELECT a.id::text, coalesce(` + credentialHomeSQL + `::text, '') FROM statefs_authenticator a`
	theCheck := "WITH " + between(t, readCheck(t), "\nWITH ", "\n), seat AS (") + ") SELECT id::text, coalesce(home::text, '') FROM homed"
	compare := func(when string, want map[string]string, readers map[string]string) {
		t.Helper()
		known := 0
		for name, q := range readers {
			got := homes(q)
			if len(got) != len(want) {
				t.Fatalf("%s: %s answers %d credentials, want %d", when, name, len(got), len(want))
			}

			known = 0
			for id, home := range want {
				if home != "" {
					known++
				}

				if got[id] != home {
					t.Errorf("%s: %s says %q for %s, the model says %q", when, name, got[id], id, home)
				}
			}
		}

		if known < 100 || known > len(want)-100 {
			t.Fatalf("%s: %d of %d credentials have a home; the world does not test both answers", when, known, len(want))
		}
	}

	compare("this release", want, map[string]string{"the store": theStore, "the check": theCheck})
	r.exec(`UPDATE statefs_authenticator SET password_stamp = ''`)
	compare("no password has a stamp", unstamped, map[string]string{"the store": theStore, "the check": theCheck})
	r.exec(`ALTER TABLE statefs_authenticator DROP COLUMN password_stamp`)
	compare("the release before", unstamped, map[string]string{"the check": theCheck})
}

// TestCredentialHomeCheck runs the operator's file, as it is, on a staged
// database: the list names each sign-in that stops, each tenant that loses
// its last administrator and each operator with a seat in a tenant, and the
// counts say the same. It changes nothing, and it prints no secret.
func TestCredentialHomeCheck(t *testing.T) {
	r := newHomeRig(t)
	ctx := context.Background()
	a, b := r.tenant("a"), r.tenant("b")
	mine := r.tenant("mine")
	r.exec(`UPDATE statefs_tenant SET self_service = true WHERE id = $1`, mine.ID)
	cluster, _, err := r.s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatal(err)
	}

	names := map[string]string{}
	person := func(name string, seats ...any) Identity { // tenant id, age, tenant id, age ...
		id := r.identity(100)
		names[id.Username] = name
		for i := 0; i < len(seats); i += 2 {
			r.seat(id, seats[i].(string), float64(seats[i+1].(int)))
		}

		return id
	}
	adminOf := func(id Identity, tenantID string) Identity {
		r.exec(`UPDATE statefs_membership SET is_admin = true WHERE identity_id = $1 AND tenant_id = $2`, id.ID, tenantID)
		return id
	}
	binding := func(id Identity, tenantID *string, disabled bool) {
		r.exec(`INSERT INTO statefs_authenticator (identity_id, kind, material, caps, minted_in_tenant_id, disabled_at)
		        VALUES ($1, 'jwt_claims', $2, 'read,write,own,manage', $3, $4)`, id.ID, "claims-"+id.ID, tenantID,
			sql.NullTime{Time: r.base, Valid: disabled})
	}

	app := person("app", cluster.ID, 100)
	appSeat, _, err := r.s.MembershipOf(ctx, app.ID, cluster.ID)
	if err != nil {
		t.Fatal(err)
	}

	byApp, err := r.s.CreateTenant(ctx, "app-one-"+r.run, "", &appSeat.ID)
	if err != nil {
		t.Fatal(err)
	}

	byApp2, err := r.s.CreateTenant(ctx, "app-two-"+r.run, "", &appSeat.ID)
	if err != nil {
		t.Fatal(err)
	}

	// alone: one seat, all three kinds. Nothing stops.
	alone := person("alone", a.ID, 100)
	r.key(alone, &a.ID, 40)
	r.password(alone, 90)

	// two: a, then b, mine and an application's tenant. The password has
	// no home, so it stops in a, b and mine; the keys made in a stop in b.
	// None of them ever opened the application's tenant or, for a key, mine.
	two := person("two", a.ID, 100, b.ID, 50, mine.ID, 50, byApp.ID, 50)
	r.key(two, &a.ID, 90)
	r.password(two, 90)
	r.exec(`INSERT INTO statefs_token_issue (jti, identity_id, membership_id, authenticator_id, kind, expires_at)
	        SELECT 'check', a.identity_id, m.id, a.id, a.kind, now()
	          FROM statefs_authenticator a JOIN statefs_membership m ON m.identity_id = a.identity_id AND m.tenant_id = $2
	         WHERE a.identity_id = $1 AND a.kind = 'password'`, two.ID, b.ID)

	// doubt: unstamped keys made after the second seat.
	r.key(person("doubt", a.ID, 100, b.ID, 50), nil, 40)

	// returned: the only seat is not the first one.
	r.password(person("returned", a.ID, 10), 90)

	// staff: a person of a with a seat in _cluster.
	r.password(person("staff", a.ID, 100, cluster.ID, 50), 90)

	// siblings: two tenants of one application.
	r.key(person("siblings", byApp.ID, 100, byApp2.ID, 50), &byApp.ID, 90)

	// gone: the second seat is retired. Nothing opens there now, and the
	// seat still takes the proof of the password's home.
	gone := person("gone", a.ID, 100, b.ID, 50)
	r.password(gone, 90)
	r.exec(`UPDATE statefs_membership SET retired_at = now() WHERE identity_id = $1 AND tenant_id = $2`, gone.ID, b.ID)

	// Tenants and their last administrators. Each administrator has a
	// second seat in b, so the password stops.
	last := func(name string) (Identity, Tenant) {
		tn := r.tenant("of-" + name)
		id := adminOf(person(name, tn.ID, 100, b.ID, 50), tn.ID)
		r.password(id, 90)
		return id, tn
	}
	last("locked")
	narrow, narrowIn := last("narrow") // a key that cannot administer
	r.key(narrow, &narrowIn.ID, 90)
	manager, managerIn := last("manager") // a key that can
	r.key(manager, &managerIn.ID, 90)
	r.exec(`UPDATE statefs_authenticator SET caps = 'read,manage' WHERE identity_id = $1 AND kind <> 'password'`, manager.ID)
	_, pairIn := last("pair") // a second administrator keeps the password
	r.password(adminOf(person("other-of-pair", pairIn.ID, 100), pairIn.ID), 90)
	sso, _ := last("sso") // an account
	binding(sso, nil, false)
	mapped, mappedIn := last("mapped") // an identity provider seat of that tenant alone
	binding(mapped, &mappedIn.ID, false)
	off, offIn := last("off") // a disabled one
	binding(off, &offIn.ID, true)
	lapsed, lapsedIn := last("lapsed") // an expired one, and an expired key
	binding(lapsed, &lapsedIn.ID, false)
	r.key(lapsed, &lapsedIn.ID, 90)
	r.exec(`UPDATE statefs_authenticator SET caps = 'read,manage', expires_at = $2 WHERE identity_id = $1 AND kind <> 'password'`, lapsed.ID, r.base)

	// What others can do in the locked administrator's tenant does not
	// count: a member who is no administrator signs in through the
	// provider, and an administrator's key works only while its sponsor
	// signs in.
	ofLocked, _, err := r.s.TenantBySlug(ctx, "of-locked-"+r.run)
	if err != nil {
		t.Fatal(err)
	}

	binding(person("plain", ofLocked.ID, 100), nil, false)
	sponsored := adminOf(person("sponsored", ofLocked.ID, 100), ofLocked.ID)
	_, sponsoredKey := r.key(sponsored, &ofLocked.ID, 90)
	r.exec(`UPDATE statefs_authenticator SET caps = 'read,manage', sponsor_id = (SELECT id FROM statefs_membership WHERE identity_id = $2)
	         WHERE id = $1`, sponsoredKey, person("sponsor", ofLocked.ID, 100).ID)

	// ops: staff who sign in to the tenant through the provider, never to
	// _cluster. An account's provider sign-in opens no application tenant.
	ops := person("ops", a.ID, 100, cluster.ID, 50)
	r.password(ops, 90)
	binding(ops, nil, false)
	appsso := person("appsso", byApp.ID, 100, byApp2.ID, 50)
	r.key(appsso, &byApp.ID, 90)
	binding(appsso, nil, false)

	before := r.dump()
	text := readCheck(t)
	short := func(f []string) {
		for i := range f {
			f[i] = strings.ReplaceAll(f[i], "-"+r.run, "")
		}
	}
	got := r.runCheck(text, true, func(f []string) {
		if n, ok := names[f[3]]; ok {
			f[3] = n
		}

		f[1], f[11] = "", ""
		short(f)
	})
	const elsewhere, unknown = "made in another tenant", "the data does not say where it was made"
	stop := func(tenant, who, kind, reason, after, left, used string) string {
		label := "k"
		if kind == "password" {
			label = ""
		}

		return strings.Join([]string{"1", "", tenant, who, "person", kind, label, reason, after, left, used, ""}, " | ")
	}
	seat := func(finding, tenant, who, after, left string) string {
		return strings.Join([]string{finding, "", tenant, who, "person", "-", "-", "-", after, left, "-", ""}, " | ")
	}
	const none, key, idp = "none", "a password or a key", "the identity provider"
	want := []string{
		stop("_cluster", "ops", "password", unknown, "nowhere", none, "false"),
		stop("a", "ops", "password", unknown, "nowhere", idp, "false"),
		stop("app-two", "appsso", "public_key", elsewhere, "app-one", none, "false"),
		stop("b", "lapsed", "password", unknown, "nowhere", none, "false"),
		stop("of-lapsed", "lapsed", "password", unknown, "nowhere", none, "false"),
		seat("3", "of-lapsed", "lapsed", "nowhere", none),
		seat("5", "a", "ops", "nowhere", idp),
		stop("_cluster", "staff", "password", unknown, "nowhere", none, "false"),
		stop("a", "doubt", "api_key", unknown, "nowhere", none, "false"),
		stop("a", "doubt", "public_key", unknown, "nowhere", none, "false"),
		stop("a", "gone", "password", unknown, "nowhere", none, "false"),
		stop("a", "returned", "password", unknown, "nowhere", none, "false"),
		stop("a", "staff", "password", unknown, "nowhere", none, "false"),
		stop("a", "two", "password", unknown, "nowhere", key, "false"),
		stop("app-two", "siblings", "public_key", elsewhere, "app-one", none, "false"),
		stop("b", "doubt", "api_key", unknown, "nowhere", none, "false"),
		stop("b", "doubt", "public_key", unknown, "nowhere", none, "false"),
		stop("b", "locked", "password", unknown, "nowhere", none, "false"),
		stop("b", "manager", "api_key", elsewhere, "of-manager", none, "false"),
		stop("b", "manager", "password", unknown, "nowhere", none, "false"),
		stop("b", "manager", "public_key", elsewhere, "of-manager", none, "false"),
		stop("b", "mapped", "password", unknown, "nowhere", none, "false"),
		stop("b", "narrow", "api_key", elsewhere, "of-narrow", none, "false"),
		stop("b", "narrow", "password", unknown, "nowhere", none, "false"),
		stop("b", "narrow", "public_key", elsewhere, "of-narrow", none, "false"),
		stop("b", "off", "password", unknown, "nowhere", none, "false"),
		stop("b", "pair", "password", unknown, "nowhere", none, "false"),
		stop("b", "sso", "password", unknown, "nowhere", idp, "false"),
		stop("b", "two", "api_key", elsewhere, "a", none, "false"),
		stop("b", "two", "password", unknown, "nowhere", none, "true"),
		stop("b", "two", "public_key", elsewhere, "a", none, "false"),
		stop("mine", "two", "password", unknown, "nowhere", none, "false"),
		stop("of-locked", "locked", "password", unknown, "nowhere", none, "false"),
		stop("of-manager", "manager", "password", unknown, "nowhere", key, "false"),
		stop("of-mapped", "mapped", "password", unknown, "nowhere", idp, "false"),
		stop("of-narrow", "narrow", "password", unknown, "nowhere", key, "false"),
		stop("of-off", "off", "password", unknown, "nowhere", none, "false"),
		stop("of-pair", "pair", "password", unknown, "nowhere", none, "false"),
		stop("of-sso", "sso", "password", unknown, "nowhere", idp, "false"),
		seat("3", "of-locked", "locked", "nowhere", none),
		seat("3", "of-narrow", "narrow", "of-narrow", key),
		seat("3", "of-off", "off", "nowhere", none),
		seat("4", "of-mapped", "mapped", "nowhere", idp),
		seat("4", "of-sso", "sso", "nowhere", idp),
		seat("5", "a", "staff", "nowhere", none),
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the names:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	counts := r.runCheck(text, false, short)
	wantCounts := []string{
		"1 | a person or agent whose sign-in to a tenant stops | 16 | 13 | 1",
		"2 | of these: no other way in to that tenant | 15 | 9 | 1",
		"3 | a tenant whose last administrator has no sign-in left | 4 | 4 | -",
		"4 | a tenant whose last administrator has only the identity provider left | 2 | 2 | -",
		"5 | operator staff: a seat in _cluster and a seat in a tenant | 2 | 1 | -",
	}
	if !slices.Equal(counts, wantCounts) {
		t.Errorf("the counts:\n%s\nwant:\n%s", strings.Join(counts, "\n"), strings.Join(wantCounts, "\n"))
	}

	if after := r.dump(); after != before {
		t.Error("the check changed a row")
	}

	all := strings.Join(append(r.runCheck(text, true, func([]string) {}), counts...), "\n")
	for _, secret := range r.materials() {
		if strings.Contains(all, secret) {
			t.Errorf("the check prints the material %q", secret)
		}
	}

	// After the upgrade: the operator gave the locked administrator a new
	// password, and the check no longer lists that tenant.
	locked, _, err := r.s.IdentityByUsername(ctx, usernameOf(names, "locked"))
	if err != nil {
		t.Fatal(err)
	}

	if err := r.s.SetPassword(ctx, locked.ID, "hash-new", ofLocked.ID, nil); err != nil {
		t.Fatal(err)
	}

	for _, line := range r.runCheck(text, true, short) {
		if strings.HasPrefix(line, "3") && strings.Contains(line, "of-locked") {
			t.Errorf("still listed after the new password: %s", line)
		}
	}
}

// TestCredentialHomeCheckIsReadOnly: the file's own transaction refuses a
// write, whatever is put between its first and its last line.
func TestCredentialHomeCheckIsReadOnly(t *testing.T) {
	r := newHomeRig(t)
	text := forPsql(t, readCheck(t), false)
	if !strings.Contains(text, "\nBEGIN TRANSACTION READ ONLY;\nWITH ") || !strings.HasSuffix(text, ";\nROLLBACK;\n") {
		t.Fatal("the check does not run in one read-only transaction")
	}

	write := strings.Replace(text, "BEGIN TRANSACTION READ ONLY;\n", "BEGIN TRANSACTION READ ONLY;\nDELETE FROM statefs_authenticator;\n", 1)
	if _, err := r.s.db.ExecContext(context.Background(), write); err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Fatalf("a write inside the check: %v, want a refusal", err)
	}
}

func usernameOf(names map[string]string, name string) string {
	for username, n := range names {
		if n == name {
			return username
		}
	}

	return ""
}

// dump is one value for all rows of the identity tables.
func (r *homeRig) dump() string {
	r.t.Helper()
	var out string
	for _, table := range []string{"statefs_authenticator", "statefs_membership", "statefs_identity", "statefs_tenant", "statefs_token_issue"} {
		var sum string
		if err := r.s.db.QueryRowContext(context.Background(),
			fmt.Sprintf(`SELECT coalesce(md5(string_agg(t::text, '' ORDER BY t::text)), '') FROM %s t`, table)).Scan(&sum); err != nil {
			r.t.Fatal(err)
		}

		out += sum
	}

	return out
}

func (r *homeRig) materials() []string {
	r.t.Helper()
	rows, err := r.s.db.QueryContext(context.Background(), `SELECT material FROM statefs_authenticator`)
	if err != nil {
		r.t.Fatal(err)
	}

	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			r.t.Fatal(err)
		}

		out = append(out, m)
	}

	return out
}
