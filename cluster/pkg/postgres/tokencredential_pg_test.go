package postgres

import (
	"context"
	"testing"
	"time"
)

// TokenCredential answers the credential behind an acting token, for the
// change log (api/audit.go): the kind, the authenticator id, "" once the
// authenticator is removed, nothing for an unknown jti, and an error for a
// failed read.
func TestTokenCredential(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ada := f.seat("ada", tn.ID)
	key, err := f.store.AddAuthenticator(f.ctx, ada.IdentityID, "api_key", "", "material-"+newTestUUID(t), "sk_", "k", []string{"read"}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	exp := time.Now().Add(time.Hour)
	if err := f.store.RecordTokenIssue(f.ctx, "jti-key", ada.IdentityID, ada.ID, &key.ID, "api_key", exp, nil, nil); err != nil {
		t.Fatal(err)
	}

	if err := f.store.RecordTokenIssue(f.ctx, "jti-none", ada.IdentityID, ada.ID, nil, "password", exp, nil, nil); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		jti, kind, id string
		found         bool
	}{
		{"jti-key", "api_key", key.ID, true},
		{"jti-none", "password", "", true},
		{"jti-unknown", "", "", false},
	}
	for _, c := range cases {
		kind, id, found, err := f.store.TokenCredential(f.ctx, c.jti)
		if err != nil || kind != c.kind || id != c.id || found != c.found {
			t.Fatalf("%s: %q %q %v %v, want %q %q %v", c.jti, kind, id, found, err, c.kind, c.id, c.found)
		}
	}

	dead, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, _, _, err := f.store.TokenCredential(dead, "jti-key"); err == nil {
		t.Fatal("a cancelled read returned no error")
	}
}
