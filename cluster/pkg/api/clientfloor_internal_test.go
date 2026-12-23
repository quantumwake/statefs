package api

import "testing"

// TestTheOrderOfVersions follows the order of semantic versions 2.0.0,
// section 11, including its example list.
func TestTheOrderOfVersions(t *testing.T) {
	ordered := []string{
		"0.9.3",
		"0.9.10",
		"0.10.0-alpha",
		"0.10.0-alpha.1",
		"0.10.0-alpha.beta",
		"0.10.0-beta",
		"0.10.0-beta.2",
		"0.10.0-beta.11",
		"0.10.0-rc.1",
		"0.10.0",
		"0.10.1",
		"1.0.0",
		"2.0.0",
		"2.1.0",
		"2.1.1",
	}
	for i := range ordered {
		for j := range ordered {
			a, ok := parseVersion(ordered[i])
			b, ok2 := parseVersion(ordered[j])
			if !ok || !ok2 {
				t.Fatalf("parse %q or %q", ordered[i], ordered[j])
			}
			if got, want := a.less(b), i < j; got != want {
				t.Errorf("%s < %s: %v, want %v", ordered[i], ordered[j], got, want)
			}
		}
	}
}

func TestAVersionWithBuildMetadataIsItsRelease(t *testing.T) {
	a, _ := parseVersion("1.2.3+abc")
	b, _ := parseVersion("v1.2.3")
	if a.less(b) || b.less(a) {
		t.Errorf("1.2.3+abc and v1.2.3 are not equal")
	}
}

func TestUserAgentVersion(t *testing.T) {
	cases := []struct {
		ua, want string
		ok       bool
	}{
		{"parley/0.10.0", "0.10.0", true},
		{"  parley/0.10.0 (linux; amd64)", "0.10.0", true},
		{"parley/0.10.0", "0.10.0", true},
		{"statefs/0.10.0", "", false},
		{"parley", "", false},
		{"parley/", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := userAgentVersion(c.ua, "parley")
		if got != c.want || ok != c.ok {
			t.Errorf("%q: %q %v, want %q %v", c.ua, got, ok, c.want, c.ok)
		}
	}
}

func TestParseVersion(t *testing.T) {
	valid := []string{"0.0.0", "1.2.3", "v1.2.3", "10.20.30", "1.0.0-0", "1.0.0-alpha-a.b-c", "1.0.0-x.7.z.92",
		"1.0.0+20130313144700", "1.0.0-beta+exp.sha.5114f85", "1.0.0+21AF26D3---117B344092BD", "1.0.0+001"}
	for _, s := range valid {
		if _, ok := parseVersion(s); !ok {
			t.Errorf("%q: not a version, want one", s)
		}
	}
	invalid := []string{"", "v", "1", "1.2", "1.2.3.4", "01.2.3", "1.02.3", "1.2.03", "1.2.3-", "1.2.3+",
		"1.2.3-01", "1.2.3-a..b", "1.2.3+a..b", "1.2.3+a_b", "1.2.3-a_b", "-1.2.3", "+1.2.3", "1.2.3 ", "1._2.3", "vv1.2.3"}
	for _, s := range invalid {
		if _, ok := parseVersion(s); ok {
			t.Errorf("%q: a version, want none", s)
		}
	}
}
