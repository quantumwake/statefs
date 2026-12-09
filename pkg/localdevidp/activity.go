// activity.go is the provider's short memory of what it did: the last
// MaxActivity sign-ins (each id_token it issued, by which grant, to which
// client, for whom) and refusals (a wrong password on the sign-in or
// device page). The admin page (admin.go) reads it.
//
// An entry keeps the id_token's DECODED claims, never the token: nothing
// read from the log can be presented to a directory. It lives in memory
// only, so a restart empties it.
package localdevidp

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// MaxActivity is how many entries the activity log keeps; the oldest
// goes first.
const MaxActivity = 200

// Activity kinds.
const (
	ActivityToken   = "token"   // an id_token was issued
	ActivityRefused = "refused" // a wrong username or password
)

// Activity is one entry of the log.
type Activity struct {
	At       time.Time      `json:"at"`
	Kind     string         `json:"kind"`             // ActivityToken or ActivityRefused
	Grant    string         `json:"grant"`            // authorization_code, the device grant, refresh_token, mint, admin
	Client   string         `json:"client,omitempty"` // the client_id ("" for the mint form and an unknown device code)
	Username string         `json:"username,omitempty"`
	Claims   map[string]any `json:"claims,omitempty"` // the issued id_token's payload, decoded; never the token
	Refresh  bool           `json:"refresh_token,omitempty"`
}

// activityLog is a bounded, newest-last list.
type activityLog struct {
	mu      sync.Mutex
	entries []Activity
}

func (l *activityLog) add(a Activity) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, a)
	if over := len(l.entries) - MaxActivity; over > 0 {
		l.entries = append([]Activity(nil), l.entries[over:]...)
	}
}

// newestFirst answers a copy of the log, newest first.
func (l *activityLog) newestFirst() []Activity {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Activity, len(l.entries))
	for i, a := range l.entries {
		out[len(l.entries)-1-i] = a
	}

	return out
}

func (l *activityLog) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = nil
}

// Activity answers the log, newest first.
func (p *IdP) Activity() []Activity { return p.activity.newestFirst() }

// recordToken logs one issued id_token by its decoded claims.
func (p *IdP) recordToken(grant, client, username, token string, refresh bool) {
	p.activity.add(Activity{At: p.now().UTC(), Kind: ActivityToken, Grant: grant, Client: client, Username: username,
		Claims: decodeClaims(token), Refresh: refresh})
}

// recordRefusal logs a sign-in refused for a wrong username or password.
func (p *IdP) recordRefusal(grant, client, username string) {
	p.activity.add(Activity{At: p.now().UTC(), Kind: ActivityRefused, Grant: grant, Client: client, Username: username})
}

// decodeClaims answers a compact token's payload, or nil when it is not
// one. The signature is not checked: the token is the provider's own.
func decodeClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}

	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}

	return claims
}
