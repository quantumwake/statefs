package ticket

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// No list and an empty list are different (RFC-0035 §4.4), and the
// difference must survive the signed round trip: a lost empty list would
// turn "nothing is allowed" into "everything is allowed".
func TestKindsSurviveTheSignedRoundTrip(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		kinds     []string
		wantField string // in the JSON; "" = the field is not there
		allowed   []string
		refused   []string
	}{
		{"no limit", nil, "", []string{"post.comment", ""}, nil},
		{"nothing is allowed", []string{}, `"kinds":[]`, nil, []string{"post.comment", ""}},
		{"a list", []string{"post.comment", "post.claim"}, `"kinds":["post.comment","post.claim"]`,
			[]string{"post.comment", "post.claim"}, []string{"Post.Comment", "post.comment ", "post", ""}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Payload{Sub: "coder", Namespace: "ns1", Verbs: []string{VerbWrite}, Exp: time.Now().Add(time.Minute).Unix(), Kinds: tc.kinds}
			body, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}

			if tc.wantField == "" && strings.Contains(string(body), "kinds") {
				t.Fatalf("a ticket with no limit has a kinds field: %s", body)
			}

			if !strings.Contains(string(body), tc.wantField) {
				t.Fatalf("payload = %s, want %s in it", body, tc.wantField)
			}

			raw, err := Mint(priv, p)
			if err != nil {
				t.Fatal(err)
			}

			got, err := Verify(pub, raw, time.Now(), 0)
			if err != nil {
				t.Fatal(err)
			}

			if (got.Kinds == nil) != (tc.kinds == nil) {
				t.Fatalf("kinds = %#v after the round trip, want %#v", got.Kinds, tc.kinds)
			}

			for _, kind := range tc.allowed {
				if !got.AllowsKind(kind) {
					t.Errorf("kind %q is refused, want allowed", kind)
				}
			}

			for _, kind := range tc.refused {
				if got.AllowsKind(kind) {
					t.Errorf("kind %q is allowed, want refused", kind)
				}
			}
		})
	}
}

// A ticket from before this change has no kinds field and stays valid with
// no limit. A reader from before this change ignores the field.
func TestKindsAreCompatibleInBothDirections(t *testing.T) {
	var now Payload
	if err := json.Unmarshal([]byte(`{"sub":"coder","ns":"ns1","verbs":["write"],"exp":1}`), &now); err != nil {
		t.Fatal(err)
	}

	if now.Kinds != nil || !now.AllowsKind("anything") {
		t.Fatalf("an earlier ticket got a limit: %#v", now.Kinds)
	}

	body, err := json.Marshal(Payload{Sub: "coder", Namespace: "ns1", Verbs: []string{VerbWrite}, Kinds: []string{"post.comment"}})
	if err != nil {
		t.Fatal(err)
	}

	var earlier struct {
		Sub   string   `json:"sub"`
		Verbs []string `json:"verbs"`
	}
	if err := json.Unmarshal(body, &earlier); err != nil || earlier.Sub != "coder" || len(earlier.Verbs) != 1 {
		t.Fatalf("an earlier reader cannot read the ticket: %v %+v", err, earlier)
	}
}
