package api_test

import "testing"

// RFC-0036 §4: each ticket names the node group that owns the namespace, so a
// member of another group can refuse it.
func TestTicketNamesTheOwnerGroup(t *testing.T) {
	w := newKindsWorld(t)
	for _, verbs := range []string{"read", "write", "read,write"} {
		payload, _ := mintKinds(t, w.ts, w.owner, "chat", verbs)
		if payload.Group == "" {
			t.Errorf("a %s ticket has no group", verbs)
		}
	}
}
