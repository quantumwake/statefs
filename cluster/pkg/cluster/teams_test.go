package cluster

import (
	"slices"
	"testing"
)

// TestResolveGrant is the table of RFC-0039 §6.3 examples 1 to 8, plus a
// direct none and an order check. Owner and administrator access are not
// in this function (rule 1).
func TestResolveGrant(t *testing.T) {
	reviewers := TeamGrant{Name: "reviewers", Access: GrantWrite, Kinds: []string{"post.decision"}}
	writers := TeamGrant{Name: "writers", Access: GrantWrite}
	readers := TeamGrant{Name: "readers", Access: GrantRead}

	cases := []struct {
		name   string
		direct DirectGrant
		teams  []TeamGrant
		want   EffectiveGrant
	}{
		{
			name:  "example 1: higher access, kinds of the write team",
			teams: []TeamGrant{readers, reviewers},
			want:  EffectiveGrant{Access: GrantWrite, Kinds: []string{"post.decision"}, Source: []string{"readers", "reviewers"}},
		},
		{
			name:  "example 2: write with no kinds",
			teams: []TeamGrant{writers},
			want:  EffectiveGrant{Access: GrantWrite, Source: []string{"writers"}},
		},
		{
			name:   "example 3: a direct read replaces the team",
			direct: DirectGrant{Exists: true, Access: GrantRead},
			teams:  []TeamGrant{reviewers},
			want:   EffectiveGrant{Access: GrantRead, Source: []string{GrantSourceDirect}},
		},
		{
			name:   "example 4: a direct write replaces the team kinds",
			direct: DirectGrant{Exists: true, Access: GrantWrite, Kinds: []string{}},
			teams:  []TeamGrant{reviewers},
			want:   EffectiveGrant{Access: GrantWrite, Kinds: []string{}, Source: []string{GrantSourceDirect}},
		},
		{
			name:   "example 5: a direct write, no team",
			direct: DirectGrant{Exists: true, Access: GrantWrite, Kinds: []string{"post.decision"}},
			want:   EffectiveGrant{Access: GrantWrite, Kinds: []string{"post.decision"}, Source: []string{GrantSourceDirect}},
		},
		{
			name: "example 6: no grant",
		},
		{
			name: "example 7: the sponsor's teams are not passed in",
		},
		{
			name:  "example 8: the agent seat is in the team",
			teams: []TeamGrant{writers},
			want:  EffectiveGrant{Access: GrantWrite, Source: []string{"writers"}},
		},
		{
			name:   "a direct none removes the team grant",
			direct: DirectGrant{Exists: true, Access: GrantNone, Kinds: []string{"post.decision"}},
			teams:  []TeamGrant{reviewers},
			want:   EffectiveGrant{Source: []string{GrantSourceDirect}},
		},
		{
			name:  "row order does not change the kinds",
			teams: []TeamGrant{{Name: "zeta", Access: GrantWrite, Kinds: []string{"b", "a"}}, {Name: "alpha", Access: GrantWrite, Kinds: []string{"a", "c"}}},
			want:  EffectiveGrant{Access: GrantWrite, Kinds: []string{"a", "c", "b"}, Source: []string{"alpha", "zeta"}},
		},
		{
			name:  "the same teams in the other order",
			teams: []TeamGrant{{Name: "alpha", Access: GrantWrite, Kinds: []string{"a", "c"}}, {Name: "zeta", Access: GrantWrite, Kinds: []string{"b", "a"}}},
			want:  EffectiveGrant{Access: GrantWrite, Kinds: []string{"a", "c", "b"}, Source: []string{"alpha", "zeta"}},
		},
		{
			name:  "a team access other than read or write is no grant",
			teams: []TeamGrant{{Name: "reviewers", Access: "none", Kinds: []string{"post.decision"}}},
		},
		{
			name:  "a read team gives no kinds",
			teams: []TeamGrant{{Name: "readers", Access: GrantRead, Kinds: []string{"post.decision"}}},
			want:  EffectiveGrant{Access: GrantRead, Source: []string{"readers"}},
		},
		{
			// A write team with no kinds must not pick up a read team's
			// kinds. Example 1 hides that, because both teams name the
			// same kind.
			name: "a read team's kinds do not join a write team",
			teams: []TeamGrant{
				{Name: "readers", Access: GrantRead, Kinds: []string{"x"}},
				{Name: "writers", Access: GrantWrite},
			},
			want: EffectiveGrant{Access: GrantWrite, Source: []string{"readers", "writers"}},
		},
		{
			// An empty name and an access other than read or write are
			// not a grant. A repeated name is folded: the write stays,
			// and a later read does not remove it. An empty kind and a
			// repeated kind inside one write team are not a kind.
			name: "empty names, repeated names, and other access values are folded",
			teams: []TeamGrant{
				{Name: "", Access: GrantWrite, Kinds: []string{"no"}},
				{Name: "keepers", Access: "none", Kinds: []string{"no"}},
				{Name: "keepers", Access: GrantWrite, Kinds: []string{"", "z", "z"}},
				{Name: "keepers", Access: GrantRead, Kinds: []string{"no"}},
			},
			want: EffectiveGrant{Access: GrantWrite, Kinds: []string{"z"}, Source: []string{"keepers"}},
		},
		{
			// 'B' sorts before 'a' in byte order. A dictionary collation
			// would put alpha first.
			name: "team names sort by byte order",
			teams: []TeamGrant{
				{Name: "alpha", Access: GrantWrite, Kinds: []string{"a"}},
				{Name: "Beta", Access: GrantWrite, Kinds: []string{"b"}},
			},
			want: EffectiveGrant{Access: GrantWrite, Kinds: []string{"b", "a"}, Source: []string{"Beta", "alpha"}},
		},
		{
			// The same name twice used to follow the caller's order,
			// because the sort was not stable and the second row was
			// dropped. Both orders are one write grant.
			name: "a repeated name keeps write when read is listed first",
			teams: []TeamGrant{
				{Name: "x", Access: GrantRead, Kinds: []string{"no"}},
				{Name: "x", Access: GrantWrite, Kinds: []string{"k"}},
			},
			want: EffectiveGrant{Access: GrantWrite, Kinds: []string{"k"}, Source: []string{"x"}},
		},
		{
			name: "a repeated name keeps write when write is listed first",
			teams: []TeamGrant{
				{Name: "x", Access: GrantWrite, Kinds: []string{"k"}},
				{Name: "x", Access: GrantRead, Kinds: []string{"no"}},
			},
			want: EffectiveGrant{Access: GrantWrite, Kinds: []string{"k"}, Source: []string{"x"}},
		},
		{
			name: "two write rows of one name keep both kinds",
			teams: []TeamGrant{
				{Name: "x", Access: GrantWrite, Kinds: []string{"b"}},
				{Name: "x", Access: GrantWrite, Kinds: []string{"a"}},
			},
			want: EffectiveGrant{Access: GrantWrite, Kinds: []string{"a", "b"}, Source: []string{"x"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveGrant(tc.direct, tc.teams)
			if got.Access != tc.want.Access || !slices.Equal(got.Source, tc.want.Source) || !slices.Equal(got.Kinds, tc.want.Kinds) {
				t.Fatalf("got access %q kinds %q source %q, want access %q kinds %q source %q",
					got.Access, got.Kinds, got.Source, tc.want.Access, tc.want.Kinds, tc.want.Source)
			}

			if tc.want.Access == "" && got.HasAccess() {
				t.Fatal("empty access still reports access")
			}
		})
	}
}
