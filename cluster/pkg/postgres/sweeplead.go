package postgres

import (
	"context"
	"database/sql"
	"sync"
)

// SweepLead elects ONE active sweeper among any number of directory
// instances sharing the same Postgres, using a session-scoped advisory
// lock. Every instance serves the API (the database is the state — reads
// and writes are safe from anywhere); only the lock holder runs the
// background sweeps (reapers, failover promotions), so multiple
// directories never double-sweep or double-announce.
//
// How it behaves:
//   - TryAcquire is called every sweep tick. The holder answers true
//     cheaply (a ping on its pinned connection); everyone else answers
//     false and stands by.
//   - The lock lives on a dedicated connection. If the holder crashes or
//     loses its connection, Postgres releases the lock by itself and the
//     next instance's TryAcquire wins — failover of the SWEEPER needs no
//     extra machinery.
//
// This is the "for now" coordination layer the directory needs; if the
// referee ever moves off Postgres (etcd, DynamoDB), this is the one piece
// that gets swapped — the sweeps themselves don't change.
type SweepLead struct {
	db *sql.DB

	mu   sync.Mutex
	conn *sql.Conn // non-nil while we hold the lock
}

// SweepLead returns the store's sweeper-election handle.
func (s *Store) SweepLead() *SweepLead {
	return &SweepLead{db: s.db}
}

// TryAcquire reports whether THIS instance is the active sweeper right
// now. It re-verifies an existing hold (and quietly re-acquires after a
// dropped connection), so callers just gate each sweep on it.
func (l *SweepLead) TryAcquire(ctx context.Context) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Already holding: confirm the connection (and with it, the lock) is
	// still alive.
	if l.conn != nil {
		if err := l.conn.PingContext(ctx); err == nil {
			return true, nil
		}

		_ = l.conn.Close()
		l.conn = nil
	}

	conn, err := l.db.Conn(ctx)
	if err != nil {
		return false, err
	}

	var got bool
	err = conn.QueryRowContext(ctx,
		`SELECT pg_try_advisory_lock(hashtext('statefs-cluster'), hashtext('sweeper'))`).Scan(&got)
	if err != nil || !got {
		_ = conn.Close()
		return false, err
	}

	l.conn = conn
	return true, nil
}

// Release gives the lock up voluntarily (shutdown). The unlock must be
// EXPLICIT: sql.Conn.Close returns the connection to the pool — the
// Postgres session (and with it, the lock) lives on. Only a real
// disconnect (process death, network cut) releases it implicitly.
func (l *SweepLead) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.conn == nil {
		return
	}

	_, _ = l.conn.ExecContext(context.Background(),
		`SELECT pg_advisory_unlock(hashtext('statefs-cluster'), hashtext('sweeper'))`)
	_ = l.conn.Close()
	l.conn = nil
}
