package postgres

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// TestPassphraseAttemptsReserveAtomically pins SR-34 in the store: forty
// concurrent reservations against one token yield exactly five, the fifth
// miss destroys the token exactly once, and a hit hands its try back.
// Both token kinds. Runs against the compose Postgres (or TEST_PG_DSN).
func TestPassphraseAttemptsReserveAtomically(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())

	tenant, err := s.CreateTenant(ctx, "sr34-"+run, "sr34", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	app, err := s.CreateIdentity(ctx, "sr34-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}

	enrollHash := "sr34-enroll-" + run
	if err := s.CreateEnrollmentToken(ctx, enrollHash, app.ID, &tenant.ID, nil, []string{"read"}, time.Now().Add(time.Hour), "$argon2id$stored"); err != nil {
		t.Fatalf("create enrollment token: %v", err)
	}
	inviteHash := "sr34-invite-" + run
	if _, err := s.CreateInvitation(ctx, inviteHash, Invitation{
		TenantID: tenant.ID, Kind: "agent", Caps: []string{"read"}, NamePrefix: "sr34", UsesLeft: -1,
		SponsorAccess: "own", ExpiresAt: time.Now().Add(time.Hour), PassphraseHash: "$argon2id$stored",
	}); err != nil {
		t.Fatalf("create invitation: %v", err)
	}

	kinds := []struct {
		name    string
		reserve func() (bool, error)
		settle  func(hit bool) (bool, error)
		live    func() bool
	}{
		{"enrollment",
			func() (bool, error) { return s.ReserveEnrollmentAttempt(ctx, enrollHash, auth.MaxPassphraseAttempts) },
			func(hit bool) (bool, error) {
				return s.SettleEnrollmentAttempt(ctx, enrollHash, auth.MaxPassphraseAttempts, hit)
			},
			func() bool { _, live, _ := s.EnrollmentTokenGate(ctx, enrollHash); return live }},
		{"invitation",
			func() (bool, error) { return s.ReserveInvitationAttempt(ctx, inviteHash, auth.MaxPassphraseAttempts) },
			func(hit bool) (bool, error) {
				return s.SettleInvitationAttempt(ctx, inviteHash, auth.MaxPassphraseAttempts, hit)
			},
			func() bool { _, found, _ := s.InvitationByTokenHash(ctx, inviteHash); return found }},
	}

	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			var granted atomic.Int64
			var wg sync.WaitGroup
			for i := 0; i < 40; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ok, err := k.reserve()
					if err != nil {
						t.Error(err)
						return
					}
					if ok {
						granted.Add(1)
					}
				}()
			}
			wg.Wait()
			if granted.Load() != int64(auth.MaxPassphraseAttempts) {
				t.Fatalf("forty concurrent reservations granted %d, want exactly %d", granted.Load(), auth.MaxPassphraseAttempts)
			}

			// One of the five was the owner: the try comes back, and the
			// next reservation is granted again.
			if _, err := k.settle(true); err != nil {
				t.Fatal(err)
			}
			if ok, _ := k.reserve(); !ok {
				t.Fatal("a refunded try was not reservable again")
			}

			// Five misses settle; exactly one settlement destroys the token.
			destroyed := 0
			for i := 0; i < auth.MaxPassphraseAttempts; i++ {
				d, err := k.settle(false)
				if err != nil {
					t.Fatal(err)
				}
				if d {
					destroyed++
				}
			}
			if destroyed != 1 {
				t.Fatalf("destroyed %d times, want exactly once", destroyed)
			}
			if ok, _ := k.reserve(); ok {
				t.Fatal("a destroyed token still reserved a try")
			}
			if k.live() {
				t.Fatal("the token is still live after the fifth miss")
			}
		})
	}
}
