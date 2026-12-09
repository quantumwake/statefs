// passphrase.go — the SECOND secret on an enrollment token or invitation
// (added 2026-09-07 with invitations).
//
// An enrollment URL is a bearer secret: whoever sees it can redeem it, and
// URLs get pasted into chats, terminals, and transcripts. A passphrase is
// a second factor that never travels in the URL, so the two must be
// captured from two channels before a token is worth anything.
//
// It is a HUMAN secret — short, typed, sometimes chosen badly — so it is
// stored under argon2id, not the SHA-256 that fits a 256-bit token. The
// PHC string carries its own salt and parameters, so raising the cost
// later does not invalidate what is already stored.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters. Deliberately modest: this verifies at most five
// times per token before the token is destroyed, so the online attack is
// bounded by the counter, and these numbers make an offline attack against
// a leaked database expensive even for a weak phrase.
const (
	argonTime    = 1
	argonMemory  = 64 * 1024 // 64 MiB
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16

	// MaxPassphraseAttempts is how many WRONG passphrases a token survives.
	// The sixth attempt never happens: the fifth destroys the token
	// (single-use) or revokes it (reusable). A request that carries no
	// passphrase at all is a question, not a guess, and is not counted —
	// answering `passphrase_required` is the documented way a host learns
	// it needs one.
	MaxPassphraseAttempts = 5

	// MaxPassphraseLen bounds what a caller may hand the KDF.
	MaxPassphraseLen = 256
)

// HashPassphrase answers the PHC-encoded argon2id verifier for a
// passphrase, or "" for the empty passphrase (an unprotected token).
func HashPassphrase(passphrase string) (string, error) {
	if passphrase == "" {
		return "", nil
	}

	if len(passphrase) > MaxPassphraseLen {
		return "", errors.New("auth: passphrase too long")
	}

	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}

	key := argon2.IDKey([]byte(passphrase), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version,
		argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// CheckPassphrase verifies a passphrase against a stored PHC string in
// constant time. An empty stored hash means the token carries no
// passphrase, and then only an empty passphrase matches — a caller who
// invents one for an unprotected token is simply wrong, not privileged.
func CheckPassphrase(stored, passphrase string) bool {
	if stored == "" {
		return passphrase == ""
	}

	if passphrase == "" || len(passphrase) > MaxPassphraseLen {
		return false
	}

	salt, want, time, memory, threads, ok := parsePHC(stored)
	if !ok {
		return false
	}

	got := argon2.IDKey([]byte(passphrase), salt, time, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// parsePHC reads back what HashPassphrase wrote, so a cost raised later
// still verifies everything stored before it.
func parsePHC(s string) (salt, key []byte, time, memory uint32, threads uint8, ok bool) {
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return nil, nil, 0, 0, 0, false
	}

	var m, t, p uint64
	for _, kv := range strings.Split(parts[3], ",") {
		name, value, found := strings.Cut(kv, "=")
		n, err := strconv.ParseUint(value, 10, 32)
		if !found || err != nil {
			return nil, nil, 0, 0, 0, false
		}

		switch name {
		case "m":
			m = n
		case "t":
			t = n
		case "p":
			p = n
		}
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return nil, nil, 0, 0, 0, false
	}

	key, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) == 0 || m == 0 || t == 0 || p == 0 || p > 255 {
		return nil, nil, 0, 0, 0, false
	}

	return salt, key, uint32(t), uint32(m), uint8(p), true
}

// GeneratePassphrase answers a six-word phrase from the list below —
// log2(1024^6) ≈ 60 bits, which no online attacker reaches through a
// five-attempt counter and no offline attacker reaches cheaply through
// argon2id. Words are short, unambiguous, and easy to read aloud down a
// second channel, which is the whole point of the thing.
func GeneratePassphrase() (string, error) {
	words := make([]string, 6)
	for i := range words {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passphraseWords))))
		if err != nil {
			return "", err
		}

		words[i] = passphraseWords[n.Int64()]
	}

	return strings.Join(words, "-"), nil
}
