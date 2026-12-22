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
