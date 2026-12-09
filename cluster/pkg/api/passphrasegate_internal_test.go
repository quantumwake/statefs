package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// TestCheckTokenPassphraseReservesBeforeTheKDF pins SR-34's order: the
// try is reserved before the KDF runs, so forty concurrent wrong guesses
// at one token cost five evaluations, and the thirty-five past the budget
// are refused with the same 401 and no KDF at all.
func TestCheckTokenPassphraseReservesBeforeTheKDF(t *testing.T) {
	var kdfs, reserved, settled atomic.Int64
	s := &Server{log: slog.Default(), checkPassphrase: func(string, string) bool {
		kdfs.Add(1)
		return false
	}}
	attempts := passphraseAttempts{
		reserve: func(context.Context) (bool, error) {
			return reserved.Add(1) <= int64(auth.MaxPassphraseAttempts), nil
		},
		settle: func(_ context.Context, hit bool) (bool, error) {
			if hit {
				t.Error("a wrong passphrase settled as a hit")
			}
			return settled.Add(1) == int64(auth.MaxPassphraseAttempts), nil
		},
	}

	var wg sync.WaitGroup
	var refused atomic.Int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/auth/enroll", nil)
			if s.checkTokenPassphrase(rec, req, "$argon2id$stored", "not-the-phrase", attempts) {
				t.Error("a wrong passphrase passed the gate")
			}
			var e struct{ Code string }
			_ = json.Unmarshal(rec.Body.Bytes(), &e)
			if rec.Code != http.StatusUnauthorized || e.Code != "passphrase_invalid" {
				t.Errorf("refusal = %d %s, want 401 passphrase_invalid", rec.Code, rec.Body.String())
			}
			refused.Add(1)
		}()
	}
	wg.Wait()

	if kdfs.Load() != int64(auth.MaxPassphraseAttempts) {
		t.Fatalf("forty concurrent guesses evaluated the KDF %d times, want exactly %d", kdfs.Load(), auth.MaxPassphraseAttempts)
	}
	if settled.Load() != kdfs.Load() {
		t.Fatalf("settled %d tries for %d KDFs: every evaluation settles exactly once", settled.Load(), kdfs.Load())
	}
	if refused.Load() != 40 {
		t.Fatalf("refused %d of 40", refused.Load())
	}
}

// TestCheckTokenPassphraseHitHandsTheTryBack: a correct passphrase is not
// a guess — it settles as a hit (the store refunds the try) and passes.
func TestCheckTokenPassphraseHitHandsTheTryBack(t *testing.T) {
	s := &Server{log: slog.Default(), checkPassphrase: func(string, string) bool { return true }}
	var hits int
	attempts := passphraseAttempts{
		reserve: func(context.Context) (bool, error) { return true, nil },
		settle: func(_ context.Context, hit bool) (bool, error) {
			if hit {
				hits++
			}
			return false, nil
		},
	}
	rec := httptest.NewRecorder()
	if !s.checkTokenPassphrase(rec, httptest.NewRequest(http.MethodPost, "/auth/enroll", nil), "$argon2id$stored", "correct", attempts) {
		t.Fatalf("the correct passphrase was refused: %d %s", rec.Code, rec.Body.String())
	}
	if hits != 1 {
		t.Fatalf("hit settlements = %d, want 1", hits)
	}
}

// TestCheckTokenPassphraseBusyGateRefusesWithoutReserving: when no KDF
// slot comes free in time the host gets a 503 it can retry, and the
// token's budget is untouched — the reservation never happened.
func TestCheckTokenPassphraseBusyGateRefusesWithoutReserving(t *testing.T) {
	gate := auth.NewKDFGate(1, 20*time.Millisecond)
	release, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	saved := auth.KDF
	auth.KDF = gate
	defer func() { auth.KDF = saved }()

	s := &Server{log: slog.Default(), checkPassphrase: func(string, string) bool {
		t.Error("the KDF ran without a slot")
		return false
	}}
	attempts := passphraseAttempts{
		reserve: func(context.Context) (bool, error) { t.Error("a busy gate reserved a try"); return true, nil },
		settle:  func(context.Context, bool) (bool, error) { return false, nil },
	}
	rec := httptest.NewRecorder()
	if s.checkTokenPassphrase(rec, httptest.NewRequest(http.MethodPost, "/auth/enroll", nil), "$argon2id$stored", "anything", attempts) {
		t.Fatal("a busy gate let the request through")
	}
	var e struct{ Code string }
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if rec.Code != http.StatusServiceUnavailable || e.Code != "kdf_busy" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("busy refusal = %d %s Retry-After=%q, want 503 kdf_busy with Retry-After", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
}
