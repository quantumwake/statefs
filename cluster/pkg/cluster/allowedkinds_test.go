package cluster

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The join of RFC-0035 §4.2.
func TestAllowedKindsForWriter(t *testing.T) {
	rules := AllowedKinds{Everyone: []string{"post.comment", "post.claim"}, ByGrant: []string{"post.ask_merge", "post.decision"}}
	cases := []struct {
		name    string
		rules   AllowedKinds
		granted []string
		want    []string
	}{
		{"no kinds in the grant", rules, nil, []string{"post.comment", "post.claim"}},
		{"a by_grant kind", rules, []string{"post.ask_merge"}, []string{"post.comment", "post.claim", "post.ask_merge"}},
		{"a kind that is not in by_grant gives nothing", rules, []string{"post.ask_delete"}, []string{"post.comment", "post.claim"}},
		{"another letter case gives nothing", rules, []string{"Post.Decision"}, []string{"post.comment", "post.claim"}},
		{"a kind two times in the grant", rules, []string{"post.decision", "post.decision"}, []string{"post.comment", "post.claim", "post.decision"}},
		{"two empty lists: nothing, also with a grant", AllowedKinds{}, []string{"post.decision"}, []string{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.rules.ForWriter(tc.granted)
			if got == nil {
				t.Fatal("nil, which means no limit in a ticket")
			}

			if !slices.Equal(got, tc.want) {
				t.Fatalf("kinds = %q, want %q", got, tc.want)
			}
		})
	}

	if len(rules.Everyone) != 2 {
		t.Fatalf("the join changed the rules: %q", rules.Everyone)
	}
}

func TestAllowedKindsValidate(t *testing.T) {
	many := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("post.k%d", i)
		}

		return out
	}

	cases := []struct {
		name  string
		rules AllowedKinds
		ok    bool
	}{
		{"two empty lists", AllowedKinds{Everyone: []string{}, ByGrant: []string{}}, true},
		{"normal names", AllowedKinds{Everyone: []string{"post.comment", "Pod", "a:b/c-d_e.1"}, ByGrant: []string{"post.decision"}}, true},
		{"32 kinds in total", AllowedKinds{Everyone: many(32)[:20], ByGrant: many(32)[20:]}, true},
		{"33 kinds in total", AllowedKinds{Everyone: many(33)[:20], ByGrant: many(33)[20:]}, false},
		{"64 bytes", AllowedKinds{Everyone: []string{strings.Repeat("k", 64)}}, true},
		{"65 bytes", AllowedKinds{Everyone: []string{strings.Repeat("k", 65)}}, false},
		{"an empty name", AllowedKinds{Everyone: []string{""}}, false},
		{"two times in one list", AllowedKinds{Everyone: []string{"a", "a"}}, false},
		{"in the two lists", AllowedKinds{Everyone: []string{"a"}, ByGrant: []string{"a"}}, false},
		{"a space", AllowedKinds{ByGrant: []string{"post comment"}}, false},
		{"a line end", AllowedKinds{ByGrant: []string{"post.comment\n"}}, false},
		{"a Cyrillic letter that looks like o", AllowedKinds{ByGrant: []string{"post.decisiоn"}}, false},
		{"bytes that are not UTF-8", AllowedKinds{ByGrant: []string{"a\xff"}}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.rules.Validate(); (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
