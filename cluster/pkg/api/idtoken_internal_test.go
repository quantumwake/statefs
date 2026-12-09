package api

import (
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

func TestPickJWTBinding(t *testing.T) {
	b := func(material string) postgres.JWTBinding { return postgres.JWTBinding{Material: material} }
	sizes := map[string]int{"u": 2, "t": 2, "ut": 3, "uta": 4}
	cases := []struct {
		name   string
		found  []postgres.JWTBinding
		want   bindingOutcome
		winner string
	}{
		{"none", nil, bindingNone, ""},
		{"one", []postgres.JWTBinding{b("u")}, bindingOne, "u"},
		{"most claims wins", []postgres.JWTBinding{b("u"), b("uta"), b("ut")}, bindingOne, "uta"},
		{"tie at the top refuses", []postgres.JWTBinding{b("u"), b("t")}, bindingTie, ""},
		{"a tie below the winner is no tie", []postgres.JWTBinding{b("u"), b("t"), b("ut")}, bindingOne, "ut"},
		{"an unknown material is no match", []postgres.JWTBinding{b("zzz")}, bindingNone, ""},
	}
	for _, c := range cases {
		got, outcome := pickJWTBinding(c.found, sizes)
		if outcome != c.want || got.Material != c.winner {
			t.Fatalf("%s: got %q/%d, want %q/%d", c.name, got.Material, outcome, c.winner, c.want)
		}
	}
}

// JWTSeatUsernames is jwtSeatUsernames for the external tests.
var JWTSeatUsernames = jwtSeatUsernames

// Finding 6: a derived username never names two bindings. The plain
// <tenant>.<seat> is offered only when nothing else could produce it;
// otherwise (and as the fallback) the binding's hash is appended.
func TestJWTSeatUsernames(t *testing.T) {
	hashOf := func(material string) string {
		names := jwtSeatUsernames("t", "x", material)
		return names[len(names)-1][len("t.x"):]
	}

	m := func(tenant, seat string) string { return "{" + tenant + "|" + seat + "}" } // any distinct material
	cases := []struct {
		tenant, seat string
		plain        bool
		base         string
	}{
		{"demo", "alice", true, "demo.alice"},
		{"demo", "alice@example.com", true, "demo.alice@example.com"},
		{"demo", "Alice", false, "demo.alice"},   // lower-casing is sanitising
		{"demo", "a b/c", false, "demo.a-b-c"},   // replaced characters
		{"demo", "ünï", false, "demo.-n-"},       // non-ASCII
		{"de.mo", "alice", false, "de.mo.alice"}, // a dotted tenant could split two ways
		{"demo", "alice-0123456789ab", false, "demo.alice-0123456789ab"},
		{"demo", strings.Repeat("x", 100), false, "demo." + strings.Repeat("x", 63-13-5)},
	}
	for _, c := range cases {
		material := m(c.tenant, c.seat)
		names := jwtSeatUsernames(c.tenant, c.seat, material)
		hashed := c.base
		if len(hashed) > 63-13 {
			hashed = hashed[:63-13]
		}

		hashed += hashOf(material)
		want := []string{hashed}
		if c.plain {
			want = []string{c.base, hashed}
		}

		if strings.Join(names, " ") != strings.Join(want, " ") {
			t.Fatalf("%s + %s: %v, want %v", c.tenant, c.seat, names, want)
		}

		for _, n := range names {
			if !slugRe.MatchString(n) || len(n) > 63 {
				t.Fatalf("%q breaks the username rule", n)
			}
		}
	}

	// The review's ambiguities: each pair now lands on different names.
	pairs := [][2][2]string{
		{{"a", "b.c"}, {"a.b", "c"}},
		{{"demo", "alice"}, {"demo", "Alice"}},
		{{"demo", "a b"}, {"demo", "a-b"}},
		{{"demo", strings.Repeat("x", 70)}, {"demo", strings.Repeat("x", 71)}},
	}
	for _, p := range pairs {
		x := jwtSeatUsernames(p[0][0], p[0][1], m(p[0][0], p[0][1]))
		y := jwtSeatUsernames(p[1][0], p[1][1], m(p[1][0], p[1][1]))
		for _, a := range x {
			for _, b := range y {
				if a == b {
					t.Fatalf("%v and %v can both be named %q", p[0], p[1], a)
				}
			}
		}
	}
}

func TestIDTokenTTL(t *testing.T) {
	if ttl, ok := idTokenTTL(time.Now().Add(2 * time.Minute)); !ok || ttl < 119*time.Second || ttl > 2*time.Minute {
		t.Fatalf("2 minutes left: %v %v", ttl, ok)
	}

	if ttl, ok := idTokenTTL(time.Now().Add(time.Hour)); !ok || ttl != ActingTokenTTL {
		t.Fatalf("an hour left: %v %v", ttl, ok)
	}

	for _, exp := range []time.Time{time.Now(), time.Now().Add(-time.Minute), time.Now().Add(500 * time.Millisecond)} {
		if _, ok := idTokenTTL(exp); ok {
			t.Fatalf("nothing left (%v) still minted", time.Until(exp))
		}
	}
}
