package oidcauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// storeVersion is the tokens/oidc.json format.
const storeVersion = 1

// tokens is tokens/oidc.json: one person's sign-in to one issuer and
// client. It is written 0600, atomically, and never printed.
type tokens struct {
	Version      int    `json:"version"`
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	Subject      string `json:"sub"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Expiry       int64  `json:"exp"`             // the id_token's exp, unix seconds
	Nonce        string `json:"nonce,omitempty"` // the sign-in's nonce; a refreshed id_token may repeat only this one

	// The token endpoint discovery named at sign-in (issuer-checked then),
	// so a refresh needs one round trip, not two. Sign in again to pick up
	// a provider that moved it.
	TokenEndpoint string `json:"token_endpoint,omitempty"`
}

// store is the token file and its lock inside one state directory.
type store struct {
	dir string // <state>/tokens
}

func newStore(stateDir string) store { return store{dir: filepath.Join(stateDir, "tokens")} }

func (s store) path() string     { return filepath.Join(s.dir, "oidc.json") }
func (s store) lockPath() string { return filepath.Join(s.dir, ".lock") }

// errNoTokens is an absent token file: the person never signed in, or
// signed out, or the last refresh was refused.
var errNoTokens = errors.New("oidcauth: no stored sign-in")

// load reads the token file. On unix it refuses a file other users could
// read, the way ssh refuses a loose private key.
func (s store) load() (tokens, error) {
	info, err := os.Stat(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return tokens{}, errNoTokens
	}

	if err != nil {
		return tokens{}, fmt.Errorf("oidcauth: token store: %v", err)
	}

	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return tokens{}, fmt.Errorf("oidcauth: %s is readable by other users (mode %04o); chmod 600 it or sign in again", s.path(), info.Mode().Perm())
	}

	raw, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return tokens{}, errNoTokens
	}

	if err != nil {
		return tokens{}, fmt.Errorf("oidcauth: token store: %v", err)
	}

	var t tokens
	if err := json.Unmarshal(raw, &t); err != nil {
		return tokens{}, fmt.Errorf("oidcauth: token store %s is corrupt; sign in again", s.path())
	}

	if t.Version != storeVersion {
		return tokens{}, fmt.Errorf("oidcauth: token store version %d is not %d; sign in again", t.Version, storeVersion)
	}

	return t, nil
}

// save writes the token file atomically: a 0600 temp file in the same
// directory, synced, then renamed over the old one, so a reader sees the
// old sign-in or the new one and never half of either.
func (s store) save(t tokens) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("oidcauth: token store: %v", err)
	}

	t.Version = storeVersion
	raw, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return fmt.Errorf("oidcauth: token store: %v", err)
	}

	tmp, err := os.CreateTemp(s.dir, ".oidc-*.json")
	if err != nil {
		return fmt.Errorf("oidcauth: token store: %v", err)
	}

	name := tmp.Name()
	defer os.Remove(name) // no-op after a successful rename

	if err := writeSynced(tmp, raw); err != nil {
		return fmt.Errorf("oidcauth: token store: %v", err)
	}

	if err := retrySharing(func() error { return os.Rename(name, s.path()) }); err != nil {
		return fmt.Errorf("oidcauth: token store: %v", err)
	}

	syncDir(s.dir)
	s.sweepTemps(name)
	return nil
}

// staleTempAge is how old a leftover temp file must be before a save
// removes it. Saves run under the refresh lock, so an older one belongs
// to a process that died between create and rename.
const staleTempAge = time.Minute

// sweepTemps removes .oidc-*.json files a crashed save left behind.
func (s store) sweepTemps(keep string) {
	matches, _ := filepath.Glob(filepath.Join(s.dir, ".oidc-*.json"))
	for _, m := range matches {
		info, err := os.Stat(m)
		if m == keep || err != nil || time.Since(info.ModTime()) < staleTempAge {
			continue
		}

		os.Remove(m)
	}
}

// syncDir makes a rename in dir durable across a crash (unix; on Windows
// a directory cannot be opened for sync, and NTFS journals the rename).
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}

	d, err := os.Open(dir)
	if err != nil {
		return
	}

	d.Sync()
	d.Close()
}

// retrySharing runs op, and on Windows retries it briefly: a rename or a
// remove fails there while another process has the file open (a peer's
// cached read of oidc.json), and that read lasts milliseconds.
func retrySharing(op func() error) error {
	err := op()
	if runtime.GOOS != "windows" {
		return err
	}

	for i := 0; err != nil && !errors.Is(err, fs.ErrNotExist) && i < 20; i++ {
		time.Sleep(25 * time.Millisecond)
		err = op()
	}

	return err
}

// writeSynced sets 0600, writes, syncs and closes f.
func writeSynced(f *os.File, raw []byte) error {
	defer f.Close()

	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return err
	}

	if _, err := f.Write(raw); err != nil {
		return err
	}

	if err := f.Sync(); err != nil {
		return err
	}

	return f.Close()
}

// clear removes the token file; an absent one is already clear.
func (s store) clear() error {
	err := retrySharing(func() error { return os.Remove(s.path()) })
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return fmt.Errorf("oidcauth: token store: %v", err)
}

// fresh answers whether the stored id_token has more than skew left.
func (t tokens) fresh(now time.Time, skew time.Duration) bool {
	return t.IDToken != "" && time.Unix(t.Expiry, 0).Add(-skew).After(now)
}
