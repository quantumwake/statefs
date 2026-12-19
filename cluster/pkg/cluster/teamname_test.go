package cluster

import "testing"

func TestCanonicalTeamName(t *testing.T) {
	ok := []struct{ in, want string }{
		{"reviewers", "reviewers"},
		{"  reviewers  ", "reviewers"},
		{"e\u0301", "\u00e9"},
		{"Reviewers", "Reviewers"},
	}
	for _, tc := range ok {
		got, yes := CanonicalTeamName(tc.in)
		if !yes || got != tc.want {
			t.Fatalf("%q: %q %v, want %q", tc.in, got, yes, tc.want)
		}
	}

	for _, name := range []string{"", " ", "direct", "Direct", "DIRECT", " direct ", "di\u200brect", "rev\u0000iew", "a\ufeff"} {
		if got, yes := CanonicalTeamName(name); yes {
			t.Fatalf("%q stored as %q", name, got)
		}
	}
}
