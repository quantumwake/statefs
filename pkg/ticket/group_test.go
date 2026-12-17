package ticket

import (
	"encoding/json"
	"strings"
	"testing"
)

// The group in a ticket (RFC-0036): a member of another group refuses it; a
// ticket from an older directory has no group and is served as before.
func TestForGroup(t *testing.T) {
	for _, c := range []struct {
		name, ticket, member string
		want                 bool
	}{
		{"the same group", "a", "a", true},
		{"another group", "a", "b", false},
		{"an older directory", "", "b", true},
		{"a member without a group", "a", "", true},
		{"another letter case is another group", "A", "a", false},
	} {
		if got := (Payload{Group: c.ticket}).ForGroup(c.member); got != c.want {
			t.Errorf("%s: ForGroup = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNoGroupIsNoField(t *testing.T) {
	b, err := json.Marshal(Payload{Namespace: "n"})
	if err != nil || strings.Contains(string(b), "group") {
		t.Fatalf("%s, %v", b, err)
	}
}
