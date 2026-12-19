package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestTokenIssueIndexesAndSweep pins DB-1: the FK columns and expires_at
// are indexed, and the sweep removes only rows whose token expired more
// than TokenIssueRetention ago — a live token and a recently expired one
// (still an audit row) stay.
func TestTokenIssueIndexesAndSweep(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	for _, idx := range []string{"idx_token_issue_identity", "idx_token_issue_authenticator", "idx_token_issue_act_membership", "idx_token_issue_expires"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'statefs_token_issue' AND indexname = $1`, idx).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("index %s is missing: a tenant delete or identity retire scans the whole table", idx)
		}
	}

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tenant, err := s.CreateTenant(ctx, "db1-"+run, "db1", nil)
	if err != nil {
		t.Fatal(err)
	}
	person, err := s.CreateIdentity(ctx, "db1-person-"+run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}
	seat, err := s.AddMembership(ctx, person.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for jti, expires := range map[string]time.Time{
		"db1-old-" + run:    now.Add(-TokenIssueRetention - time.Hour), // past retention: swept
		"db1-recent-" + run: now.Add(-time.Hour),                       // expired, still an audit row
		"db1-live-" + run:   now.Add(time.Hour),
	} {
		if err := s.RecordTokenIssue(ctx, jti, person.ID, seat.ID, nil, "password", expires, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := s.SweepTokenIssues(ctx, now); err != nil {
		t.Fatal(err)
	}
	remaining := func(jti string) bool {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_token_issue WHERE jti = $1`, jti).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if remaining("db1-old-"+run) || !remaining("db1-recent-"+run) || !remaining("db1-live-"+run) {
		t.Fatalf("after the sweep: old kept=%v recent kept=%v live kept=%v; want false, true, true",
			remaining("db1-old-"+run), remaining("db1-recent-"+run), remaining("db1-live-"+run))
	}
}
