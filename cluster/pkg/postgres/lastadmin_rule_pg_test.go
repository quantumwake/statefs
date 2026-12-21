package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
)

// The count is taken after the tenant lock and again before the commit.
// These tests are the cases that count missed when it tried to predict
// the seats the same transaction would retire.

func TestADepartureRetiresTheLastAdministrator(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	t.Run("demoted sponsor", func(t *testing.T) {
		for _, how := range []string{"leave", "remove", "disable"} {
			t.Run(how, func(t *testing.T) {
				tn, owner, _, agent := sponsorAndAgent(t, s, "dem-"+how)
				if _, err := s.SetMembershipAdmin(ctx, tn.ID, owner.Username, false); err != nil {
					t.Fatalf("demotion while the agent remains: %v", err)
				}

				if err := depart(s, ctx, how, tn, owner); !errors.Is(err, ErrLastAdmin) {
					t.Fatalf("%s after the demotion: %v, want ErrLastAdmin", how, err)
				}

				stillThere(t, s, owner.ID, tn.ID, false)
				stillThere(t, s, agent.ID, tn.ID, true)
			})
		}
	})

	t.Run("plain member", func(t *testing.T) {
		for _, how := range []string{"leave", "remove", "disable"} {
			t.Run(how, func(t *testing.T) {
				run := fmt.Sprintf("plain-%s-%d", how, time.Now().UnixNano())
				tn, err := s.CreateTenant(ctx, run, "Plain", nil)
				if err != nil {
					t.Fatal(err)
				}

				member, err := s.CreateIdentity(ctx, "mem-"+run, "person", nil)
				if err != nil {
					t.Fatal(err)
				}

				memberSeat, err := s.AddMembership(ctx, member.ID, tn.ID, false, nil)
				if err != nil {
					t.Fatal(err)
				}

				agent, err := s.CreateIdentity(ctx, "bot-"+run, "agent", nil)
				if err != nil {
					t.Fatal(err)
				}

				agentSeat, err := s.AddMembership(ctx, agent.ID, tn.ID, true, nil)
				if err != nil {
					t.Fatal(err)
				}

				if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, memberSeat.ID, agentSeat.ID); err != nil {
					t.Fatal(err)
				}

				if err := depart(s, ctx, how, tn, member); !errors.Is(err, ErrLastAdmin) {
					t.Fatalf("%s of a member who is not an administrator: %v, want ErrLastAdmin", how, err)
				}

				stillThere(t, s, member.ID, tn.ID, false)
				stillThere(t, s, agent.ID, tn.ID, true)
			})
		}
	})

	t.Run("two levels", func(t *testing.T) {
		tn, owner, _, mid := sponsorAndAgent(t, s, "chain")
		if _, err := s.SetMembershipAdmin(ctx, tn.ID, mid.Username, false); err != nil {
			t.Fatal(err)
		}

		far, err := s.CreateIdentity(ctx, "far-"+tn.Slug, "person", nil)
		if err != nil {
			t.Fatal(err)
		}

		farSeat, err := s.AddMembership(ctx, far.ID, tn.ID, true, nil)
		if err != nil {
			t.Fatal(err)
		}

		midSeat, ok, err := s.MembershipOf(ctx, mid.ID, tn.ID)
		if err != nil || !ok {
			t.Fatalf("middle seat: %v %v", ok, err)
		}

		if _, err := s.db.ExecContext(ctx,
			`UPDATE statefs_membership SET sponsor_id = $1, sponsor_signin = true WHERE id = $2`,
			midSeat.ID, farSeat.ID); err != nil {
			t.Fatal(err)
		}

		if _, err := s.RemoveMembership(ctx, tn.ID, owner.Username); !errors.Is(err, ErrLastAdmin) {
			t.Fatalf("removal through a sponsored agent: %v, want ErrLastAdmin", err)
		}

		stillThere(t, s, owner.ID, tn.ID, true)
		stillThere(t, s, mid.ID, tn.ID, false)
		stillThere(t, s, far.ID, tn.ID, true)
	})

	t.Run("disable beside a sponsored administrator", func(t *testing.T) {
		tn, owner, _, agent := sponsorAndAgent(t, s, "dis")
		if _, err := s.DisableJWTMembership(ctx, tn.ID, owner.Username); !errors.Is(err, ErrLastAdmin) {
			t.Fatalf("disable: %v, want ErrLastAdmin", err)
		}

		stillThere(t, s, owner.ID, tn.ID, true)
		stillThere(t, s, agent.ID, tn.ID, true)
	})
}

func TestAnUnsponsoredAdministratorCounts(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	for _, kind := range []string{"agent", "service"} {
		t.Run(kind, func(t *testing.T) {
			for _, how := range []string{"demote", "leave", "remove", "disable"} {
				t.Run(how, func(t *testing.T) {
					tn, person, machine := personAndMachine(t, s, kind+"-"+how, kind)
					if err := depart(s, ctx, how, tn, person); err != nil {
						t.Fatalf("%s: %v, want the %s to count", how, err, kind)
					}

					stillThere(t, s, machine.ID, tn.ID, true)
					if how == "demote" {
						if _, err := s.SetMembershipAdmin(ctx, tn.ID, person.Username, true); err != nil {
							t.Fatal(err)
						}

						m, ok, err := s.MembershipOf(ctx, person.ID, tn.ID)
						if err != nil || !ok || !m.IsAdmin {
							t.Fatalf("promotion wrote is_admin %v ok %v err %v", m.IsAdmin, ok, err)
						}
					}
				})
			}
		})
	}
}

func TestATenantWithNoWorkingAdministratorCanBeCleanedUp(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	t.Run("only administrator cannot sign in", func(t *testing.T) {
		for _, how := range []string{"demote", "remove", "disable"} {
			t.Run(how, func(t *testing.T) {
				run := fmt.Sprintf("%d", time.Now().UnixNano())
				tn, err := s.CreateTenant(ctx, "empty-"+how+"-"+run, "Empty", nil)
				if err != nil {
					t.Fatal(err)
				}

				person, err := s.CreateIdentity(ctx, "stuck-"+how+"-"+run, "person", nil)
				if err != nil {
					t.Fatal(err)
				}

				seat, err := s.AddMembership(ctx, person.ID, tn.ID, true, nil)
				if err != nil {
					t.Fatal(err)
				}

				if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_signin = true WHERE id = $1`, seat.ID); err != nil {
					t.Fatal(err)
				}

				if err := depart(s, ctx, how, tn, person); err != nil {
					t.Fatalf("%s: %v, want the cleanup to succeed", how, err)
				}
			})
		}
	})

	t.Run("seat that is not a live administrator", func(t *testing.T) {
		for _, how := range []string{"demote", "leave", "remove", "disable"} {
			t.Run(how, func(t *testing.T) {
				run := fmt.Sprintf("%d", time.Now().UnixNano())
				tn, err := s.CreateTenant(ctx, "gone-"+how+"-"+run, "Gone", nil)
				if err != nil {
					t.Fatal(err)
				}

				admin, err := s.CreateIdentity(ctx, "old-"+how+"-"+run, "person", nil)
				if err != nil {
					t.Fatal(err)
				}

				adminSeat, err := s.AddMembership(ctx, admin.ID, tn.ID, true, nil)
				if err != nil {
					t.Fatal(err)
				}

				if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, adminSeat.ID); err != nil {
					t.Fatal(err)
				}

				member, err := s.CreateIdentity(ctx, "mem-"+how+"-"+run, "person", nil)
				if err != nil {
					t.Fatal(err)
				}

				if _, err := s.AddMembership(ctx, member.ID, tn.ID, false, nil); err != nil {
					t.Fatal(err)
				}

				if err := depart(s, ctx, how, tn, member); err != nil {
					t.Fatalf("%s of a seat that is not an administrator: %v", how, err)
				}
			})
		}
	})
}

func TestAnUnknownTenantOrMemberIsNotRefused(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "unk-"+run, "Unk", nil)
	if err != nil {
		t.Fatal(err)
	}

	missingTenant := "00000000-0000-4000-8000-000000000099"
	if ok, err := s.SetMembershipAdmin(ctx, missingTenant, "nobody", false); ok || err != nil {
		t.Fatalf("demotion of an unknown tenant: %v %v, want false, nil", ok, err)
	}

	if ok, err := s.RemoveMembership(ctx, missingTenant, "nobody"); ok || err != nil {
		t.Fatalf("removal of an unknown tenant: %v %v, want false, nil", ok, err)
	}

	if ok, err := s.DisableJWTMembership(ctx, missingTenant, "nobody"); ok || err != nil {
		t.Fatalf("disable of an unknown tenant: %v %v, want false, nil", ok, err)
	}

	if ok, err := s.SetMembershipAdmin(ctx, tn.ID, "nobody-"+run, false); ok || err != nil {
		t.Fatalf("demotion of an unknown member: %v %v, want false, nil", ok, err)
	}

	if ok, err := s.RemoveMembership(ctx, tn.ID, "nobody-"+run); ok || err != nil {
		t.Fatalf("removal of an unknown member: %v %v, want false, nil", ok, err)
	}

	if ok, err := s.DisableJWTMembership(ctx, tn.ID, "nobody-"+run); ok || err != nil {
		t.Fatalf("disable of an unknown member: %v %v, want false, nil", ok, err)
	}
}

func TestTheCreatingApplicationMayRemoveTheLastAdministrator(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	cluster, ok, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil || !ok {
		t.Fatalf("cluster tenant: %v %v", ok, err)
	}

	app, err := s.CreateIdentity(ctx, "app-"+run, "application", nil)
	if err != nil {
		t.Fatal(err)
	}

	appSeat, err := s.AddMembership(ctx, app.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	tn, err := s.CreateTenant(ctx, "made-"+run, "Made", &appSeat.ID)
	if err != nil {
		t.Fatal(err)
	}

	person, err := s.CreateIdentity(ctx, "only-"+run, "person", &app.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, person.ID, tn.ID, true, &app.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.RemoveMembership(ctx, tn.ID, person.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("a removal that is not the application's: %v, want ErrLastAdmin", err)
	}

	removed, err := s.RemoveMembership(ctx, tn.ID, person.Username, true)
	if err != nil || !removed {
		t.Fatalf("the creating application's removal: %v %v", removed, err)
	}

	next, err := s.CreateIdentity(ctx, "next-"+run, "person", &app.ID)
	if err != nil {
		t.Fatal(err)
	}

	seat, err := s.AddMembership(ctx, next.ID, tn.ID, true, &app.ID)
	if err != nil || !seat.IsAdmin {
		t.Fatalf("seating the next administrator: %+v %v", seat, err)
	}
}

// TestTheCreatingApplicationMayDisableTheLastAdministrator is the same
// exception on a disable. A caller that does not pass the flag gets
// ErrLastAdmin. The creating application passes it, the seat is retired,
// and a new administrator can be seated.
func TestTheCreatingApplicationMayDisableTheLastAdministrator(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	cluster, ok, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil || !ok {
		t.Fatalf("cluster tenant: %v %v", ok, err)
	}

	app, err := s.CreateIdentity(ctx, "disapp-"+run, "application", nil)
	if err != nil {
		t.Fatal(err)
	}

	appSeat, err := s.AddMembership(ctx, app.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	tn, err := s.CreateTenant(ctx, "dismade-"+run, "Made", &appSeat.ID)
	if err != nil {
		t.Fatal(err)
	}

	person, err := s.CreateIdentity(ctx, "disonly-"+run, "person", &app.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, person.ID, tn.ID, true, &app.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.DisableJWTMembership(ctx, tn.ID, person.Username); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("a disable that is not the application's: %v, want ErrLastAdmin", err)
	}

	disabled, err := s.DisableJWTMembership(ctx, tn.ID, person.Username, true)
	if err != nil || !disabled {
		t.Fatalf("the creating application's disable: %v %v", disabled, err)
	}

	m, ok, err := s.MembershipOf(ctx, person.ID, tn.ID)
	if err != nil || !ok || m.RetiredAt == nil {
		t.Fatalf("the disabled seat: %+v ok %v err %v, want retired", m, ok, err)
	}

	next, err := s.CreateIdentity(ctx, "disnext-"+run, "person", &app.ID)
	if err != nil {
		t.Fatal(err)
	}

	seat, err := s.AddMembership(ctx, next.ID, tn.ID, true, &app.ID)
	if err != nil || !seat.IsAdmin {
		t.Fatalf("seating the next administrator: %+v %v", seat, err)
	}
}

// TestASeatedAdministratorFromAnotherTenantStillCounts: the count is of
// seats. Seating a person who is already an administrator of another
// tenant does not rewrite their password, and the administrator who can
// sign in here can leave. The seat that remains is an administrator.
// The password of that seat is made for the other tenant, and it stays there.
func TestASeatedAdministratorFromAnotherTenantStillCounts(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	here, err := s.CreateTenant(ctx, "here-"+run, "Here", nil)
	if err != nil {
		t.Fatal(err)
	}

	there, err := s.CreateTenant(ctx, "there-"+run, "There", nil)
	if err != nil {
		t.Fatal(err)
	}

	chief, err := s.CreateIdentity(ctx, "chief-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	other, err := s.CreateIdentity(ctx, "other-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, chief.ID, here.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, other.ID, there.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := s.SetPassword(ctx, chief.ID, "hash-chief", here.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := s.SetPassword(ctx, other.ID, "hash-other", there.ID, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, other.ID, here.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := s.LeaveAccountTenant(ctx, chief.ID, here.Slug); err != nil {
		t.Fatalf("the administrator who can sign in left: %v", err)
	}

	pw, ok, err := s.PasswordOf(ctx, other.Username)
	if err != nil || !ok || pw.Hash != "hash-other" || pw.HomeTenantID != there.ID {
		t.Fatalf("remaining password: %+v ok %v err %v", pw, ok, err)
	}

	stillThere(t, s, other.ID, here.ID, true)
	left, ok, err := s.MembershipOf(ctx, chief.ID, here.ID)
	if err != nil || !ok || left.RetiredAt == nil {
		t.Fatalf("the leaver: %+v ok %v err %v", left, ok, err)
	}
}

func TestDeparturesStayInOneLine(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	ops := []struct {
		name string
		run  func(context.Context, *Store, Tenant, Identity) error
	}{
		{"demote", func(ctx context.Context, s *Store, tn Tenant, id Identity) error {
			_, err := s.SetMembershipAdmin(ctx, tn.ID, id.Username, false)
			return err
		}},
		{"remove", func(ctx context.Context, s *Store, tn Tenant, id Identity) error {
			_, err := s.RemoveMembership(ctx, tn.ID, id.Username)
			return err
		}},
		{"disable", func(ctx context.Context, s *Store, tn Tenant, id Identity) error {
			_, err := s.DisableJWTMembership(ctx, tn.ID, id.Username)
			return err
		}},
		{"leave", func(ctx context.Context, s *Store, tn Tenant, id Identity) error {
			return s.LeaveAccountTenant(ctx, id.ID, tn.Slug)
		}},
	}
	const rounds = 6
	for i := range ops {
		for j := i; j < len(ops); j++ {
			name := ops[i].name + "+" + ops[j].name
			t.Run(name, func(t *testing.T) {
				for round := 0; round < rounds; round++ {
					run := fmt.Sprintf("%s-%d-%d", name, round, time.Now().UnixNano())
					tn, err := s.CreateTenant(ctx, "pair-"+run, "Pair", nil)
					if err != nil {
						t.Fatal(err)
					}

					a, err := s.CreateIdentity(ctx, "a-"+run, "person", nil)
					if err != nil {
						t.Fatal(err)
					}

					b, err := s.CreateIdentity(ctx, "b-"+run, "person", nil)
					if err != nil {
						t.Fatal(err)
					}

					if _, err := s.AddMembership(ctx, a.ID, tn.ID, true, nil); err != nil {
						t.Fatal(err)
					}

					if _, err := s.AddMembership(ctx, b.ID, tn.ID, true, nil); err != nil {
						t.Fatal(err)
					}

					opCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
					var wg sync.WaitGroup
					var errA, errB error
					start := make(chan struct{})
					wg.Add(2)
					go func() {
						defer wg.Done()
						<-start
						errA = ops[i].run(opCtx, s, tn, a)
					}()
					go func() {
						defer wg.Done()
						<-start
						errB = ops[j].run(opCtx, s, tn, b)
					}()
					close(start)
					wg.Wait()
					cancel()

					refused := 0
					for _, err := range []error{errA, errB} {
						switch {
						case err == nil:
						case errors.Is(err, ErrLastAdmin):
							refused++
						default:
							t.Fatalf("round %d: %v and %v", round, errA, errB)
						}
					}

					if refused != 1 {
						t.Fatalf("round %d: %v and %v, want exactly one ErrLastAdmin", round, errA, errB)
					}

					var live int
					if err := s.db.QueryRowContext(ctx,
						`SELECT count(*) FROM statefs_membership WHERE tenant_id = $1 AND is_admin AND retired_at IS NULL`,
						tn.ID).Scan(&live); err != nil {
						t.Fatal(err)
					}

					if live != 1 {
						t.Fatalf("round %d: %d live administrators, want 1", round, live)
					}
				}
			})
		}
	}
}

// TestInsertsDoNotWaitBehindTheTenantLock is the lock probe: a demotion
// holds the tenant row, and a new seat and a new invitation do not wait.
// The lock mode is FOR NO KEY UPDATE.
//
// A waiting session is the proof. FOR SHARE of the tenant must be blocked
// by the demotion. The new seat and the new invitation must finish while
// that lock is held, and that lock must not block them. The test's own
// deadline is the time limit.
func TestInsertsDoNotWaitBehindTheTenantLock(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, "wait-"+run, "Wait", nil)
	if err != nil {
		t.Fatal(err)
	}

	target, err := s.CreateIdentity(ctx, "target-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	seat, err := s.AddMembership(ctx, target.ID, tn.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	other, err := s.CreateIdentity(ctx, "other-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, other.ID, tn.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	fresh, err := s.CreateIdentity(ctx, "fresh-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	block, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = block.Rollback() }()
	var held string
	if err := block.QueryRowContext(ctx, `SELECT id FROM statefs_membership WHERE id = $1 FOR UPDATE`, seat.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}

	var holder int
	if err := block.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.SetMembershipAdmin(ctx, tn.ID, target.Username, false)
		done <- err
	}()

	// A granted row lock does not stay in pg_locks. The demotion locks the
	// tenant row first, then waits on the seat this transaction holds.
	demotion := awaitWaiter(t, s.db, holder, done, "the demotion")

	// FOR NO KEY UPDATE conflicts with FOR SHARE and not with FOR KEY SHARE.
	// A share that is blocked, then an insert that is not, is that mode.
	shareTx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	shareCtx, cancelShare := context.WithCancel(context.Background())
	t.Cleanup(cancelShare)
	shareDone := make(chan error, 1)
	go func() {
		var shareID string
		shareDone <- shareTx.QueryRowContext(shareCtx, `SELECT id FROM statefs_tenant WHERE id = $1 FOR SHARE`, tn.ID).Scan(&shareID)
	}()

	awaitWaiter(t, s.db, demotion, shareDone, "FOR SHARE")
	cancelShare()
	if err := <-shareDone; err == nil {
		t.Fatal("FOR SHARE took the tenant row while the demotion held it")
	}

	_ = shareTx.Rollback()
	awaitClear(t, s.db, demotion)

	seatDone := make(chan error, 1)
	go func() {
		_, err := s.AddMembership(context.Background(), fresh.ID, tn.ID, false, nil)
		seatDone <- err
	}()
	awaitFinishWhileHeld(t, s.db, demotion, seatDone, "seating a member")

	invDone := make(chan error, 1)
	go func() {
		_, err := s.CreateInvitation(context.Background(), "tok-"+run, Invitation{
			TenantID: tn.ID, Kind: "agent", UsesLeft: 1, SponsorAccess: "own",
			ExpiresAt: time.Now().Add(time.Hour),
		})
		invDone <- err
	}()
	awaitFinishWhileHeld(t, s.db, demotion, invDone, "an invitation")

	if err := block.Rollback(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("demotion after the seat lock was released: %v", err)
	}
}

// TestARedemptionDoesNotDeadlockWithADeparture is the order probe. The
// redemption holds the invitation row, then inserts a seat, while a
// departure revokes that invitation. FOR NO KEY UPDATE on the tenant row
// lets the insert finish.
func TestARedemptionDoesNotDeadlockWithADeparture(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	for _, how := range []string{"remove", "disable", "leave"} {
		t.Run(how, func(t *testing.T) {
			run := fmt.Sprintf("%s-%d", how, time.Now().UnixNano())
			tn, err := s.CreateTenant(ctx, "red-"+run, "Red", nil)
			if err != nil {
				t.Fatal(err)
			}

			keep, err := s.CreateIdentity(ctx, "keep-"+run, "person", nil)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := s.AddMembership(ctx, keep.ID, tn.ID, true, nil); err != nil {
				t.Fatal(err)
			}

			departing, err := s.CreateIdentity(ctx, "go-"+run, "person", nil)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := s.AddMembership(ctx, departing.ID, tn.ID, true, nil); err != nil {
				t.Fatal(err)
			}

			inv, err := s.CreateInvitation(ctx, "tok-"+run, Invitation{
				TenantID: tn.ID, Kind: "agent", UsesLeft: 5, SponsorAccess: "own",
				CreatedBy: &departing.ID, ExpiresAt: time.Now().Add(time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}

			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `UPDATE statefs_invitation SET uses_left = uses_left - 1 WHERE id = $1`, inv.ID); err != nil {
				t.Fatal(err)
			}

			var holder int
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				done <- depart(s, ctx, how, tn, departing)
			}()

			// The waiter blocks on the invitation row. That wait is a
			// transaction lock, not an ungranted tuple lock on the table.
			deadline := time.Now().Add(5 * time.Second)
			var waiting bool
			for {
				select {
				case err := <-done:
					t.Fatalf("departure returned before it waited on the invitation: %v%s", err, describeActivity(ctx, s.db))
				default:
				}

				n, err := blockedBy(ctx, s.db, holder)
				if err != nil {
					t.Fatal(err)
				}

				if n > 0 {
					waiting = true
					break
				}

				if time.Now().After(deadline) {
					break
				}

				time.Sleep(20 * time.Millisecond)
			}

			if !waiting {
				t.Fatalf("the departure did not wait on the invitation%s", describeActivity(ctx, s.db))
			}

			ins, cancelIns := context.WithTimeout(ctx, 3*time.Second)
			var newID string
			err = tx.QueryRowContext(ins, `INSERT INTO statefs_identity (username, kind) VALUES ($1, 'agent') RETURNING id`, "new-"+run).Scan(&newID)
			if err == nil {
				_, err = tx.ExecContext(ins, `INSERT INTO statefs_membership (identity_id, tenant_id, is_admin) VALUES ($1, $2, false)`, newID, tn.ID)
			}
			cancelIns()
			if err != nil || isLockDeadlock(err) {
				t.Fatalf("the seat insert waited or deadlocked: %v", err)
			}

			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			if err := <-done; err != nil || isLockDeadlock(err) {
				t.Fatalf("departure: %v", err)
			}
		})
	}
}

func sponsorAndAgent(t *testing.T, s *Store, prefix string) (Tenant, Identity, Membership, Identity) {
	t.Helper()
	ctx := context.Background()
	run := fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, run, prefix, nil)
	if err != nil {
		t.Fatal(err)
	}

	owner, err := s.CreateIdentity(ctx, "owner-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	ownerSeat, err := s.AddMembership(ctx, owner.ID, tn.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	agent, err := s.CreateIdentity(ctx, "agent-"+run, "agent", nil)
	if err != nil {
		t.Fatal(err)
	}

	agentSeat, err := s.AddMembership(ctx, agent.ID, tn.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, ownerSeat.ID, agentSeat.ID); err != nil {
		t.Fatal(err)
	}

	return tn, owner, ownerSeat, agent
}

func personAndMachine(t *testing.T, s *Store, prefix, kind string) (Tenant, Identity, Identity) {
	t.Helper()
	ctx := context.Background()
	run := fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	tn, err := s.CreateTenant(ctx, run, prefix, nil)
	if err != nil {
		t.Fatal(err)
	}

	person, err := s.CreateIdentity(ctx, "person-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, person.ID, tn.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	machine, err := s.CreateIdentity(ctx, kind+"-"+run, kind, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddMembership(ctx, machine.ID, tn.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	return tn, person, machine
}

func depart(s *Store, ctx context.Context, how string, tn Tenant, id Identity) error {
	switch how {
	case "demote":
		_, err := s.SetMembershipAdmin(ctx, tn.ID, id.Username, false)
		return err
	case "remove":
		_, err := s.RemoveMembership(ctx, tn.ID, id.Username)
		return err
	case "disable":
		_, err := s.DisableJWTMembership(ctx, tn.ID, id.Username)
		return err
	case "leave":
		return s.LeaveAccountTenant(ctx, id.ID, tn.Slug)
	default:
		return fmt.Errorf("unknown departure %s", how)
	}
}

func stillThere(t *testing.T, s *Store, identityID, tenantID string, admin bool) {
	t.Helper()
	m, ok, err := s.MembershipOf(context.Background(), identityID, tenantID)
	if err != nil || !ok || m.RetiredAt != nil || m.IsAdmin != admin {
		t.Fatalf("seat %s: %+v ok %v err %v, want live admin=%v", identityID, m, ok, err, admin)
	}
}

func isLockDeadlock(err error) bool {
	var pqe *pq.Error
	return errors.As(err, &pqe) && pqe.Code == "40P01"
}

// awaitWaiter returns one backend that waits on a lock holder has.
// The test deadline is the only time limit.
func awaitWaiter(t *testing.T, db *sql.DB, holder int, done <-chan error, who string) int {
	t.Helper()
	ctx := t.Context()
	for {
		select {
		case err := <-done:
			t.Fatalf("%s returned before it waited: %v%s", who, err, describeActivity(context.Background(), db))
		default:
		}

		pid, err := waitingPid(ctx, db, holder)
		if err == nil {
			return pid
		}

		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s: %v%s", who, err, describeActivity(context.Background(), db))
		}

		select {
		case <-ctx.Done():
			t.Fatalf("%s did not wait%s", who, describeActivity(context.Background(), db))
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// awaitClear returns when no session waits on blocker.
func awaitClear(t *testing.T, db *sql.DB, blocker int) {
	t.Helper()
	ctx := t.Context()
	for {
		n, err := blockedBy(ctx, db, blocker)
		if err != nil {
			t.Fatalf("lock wait: %v%s", err, describeActivity(context.Background(), db))
		}

		if n == 0 {
			return
		}

		select {
		case <-ctx.Done():
			t.Fatalf("a waiter stayed on the tenant row%s", describeActivity(context.Background(), db))
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// awaitFinishWhileHeld fails when the session in done waits on blocker.
// A slow finish is allowed. The test deadline is the time limit.
func awaitFinishWhileHeld(t *testing.T, db *sql.DB, blocker int, done <-chan error, what string) {
	t.Helper()
	ctx := t.Context()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}

			return
		default:
		}

		n, err := blockedBy(ctx, db, blocker)
		if err != nil {
			t.Fatalf("%s: %v%s", what, err, describeActivity(context.Background(), db))
		}

		if n > 0 {
			t.Fatalf("%s waited on the tenant lock%s", what, describeActivity(context.Background(), db))
		}

		select {
		case <-ctx.Done():
			t.Fatalf("%s did not finish%s", what, describeActivity(context.Background(), db))
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// waitingPid is one backend waiting on a lock the holder has.
func waitingPid(ctx context.Context, db *sql.DB, holder int) (int, error) {
	var pid int
	err := db.QueryRowContext(ctx,
		`SELECT a.pid FROM pg_stat_activity a
		  WHERE a.datname = current_database()
		    AND a.wait_event_type = 'Lock'
		    AND $1 = ANY (pg_blocking_pids(a.pid))
		  ORDER BY a.pid
		  LIMIT 1`, holder).Scan(&pid)
	return pid, err
}

// blockedBy counts sessions waiting on a lock the holder backend has.
func blockedBy(ctx context.Context, db *sql.DB, holder int) (int, error) {
	var n int
	err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_stat_activity a
		  WHERE a.datname = current_database()
		    AND a.wait_event_type = 'Lock'
		    AND $1 = ANY (pg_blocking_pids(a.pid))`, holder).Scan(&n)
	return n, err
}

// describeActivity is the failure text when a lock probe does not see the
// waiter it arranged.
func describeActivity(ctx context.Context, db *sql.DB) string {
	rows, err := db.QueryContext(ctx,
		`SELECT a.pid, coalesce(a.wait_event_type, ''), coalesce(a.wait_event, ''),
		        coalesce(a.state, ''), left(regexp_replace(a.query, '\s+', ' ', 'g'), 180)
		   FROM pg_stat_activity a
		  WHERE a.datname = current_database() AND a.pid <> pg_backend_pid()
		    AND a.state <> 'idle'
		  ORDER BY a.pid`)
	if err != nil {
		return "\n" + err.Error()
	}

	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var pid int
		var kind, event, state, query string
		if err := rows.Scan(&pid, &kind, &event, &state, &query); err != nil {
			return "\n" + err.Error()
		}

		fmt.Fprintf(&b, "\n  pid %d %s %s %s %s", pid, state, kind, event, query)
	}

	if b.Len() == 0 {
		return "\n  (no other active session)"
	}

	return b.String()
}
