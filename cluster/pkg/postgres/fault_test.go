package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// errFault is the error the fault driver returns. Grant functions wrap
// it, so a test can tell a driven failure from a real database error.
var errFault = errors.New("fault driver")

// faultHook fails one chosen call. An empty hook changes nothing, so
// setup runs on the same store as the failing call. The match is a
// substring of the SQL text the store sends.
type faultHook struct {
	mu sync.Mutex

	execContains         string
	queryContains        string
	rowsAffectedContains string
	scanContains         string
	scanCol              int
	scanVal              driver.Value
	failCommit           bool
	// failBegin makes BeginTx return the fault. The call starts no transaction.
	failBegin bool
	// forced is the error a matched exec or query returns. Nil means errFault.
	forced error
	// nextErrContains makes the rows of a matching query end with an
	// error after the first row, so rows.Err() reports it.
	nextErrContains string
}

func (h *faultHook) failNext(query string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nextErrContains != "" && strings.Contains(query, h.nextErrContains)
}

// errRows ends a result with errFault after its first row.
type errRows struct {
	driver.Rows
	seen bool
}

func (r *errRows) Next(dest []driver.Value) error {
	if r.seen {
		return errFault
	}

	r.seen = true
	return r.Rows.Next(dest)
}

func (h *faultHook) rejectExec(query string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.execContains != "" && strings.Contains(query, h.execContains)
}

func (h *faultHook) rejectQuery(query string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.queryContains != "" && strings.Contains(query, h.queryContains)
}

func (h *faultHook) failRows(query string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rowsAffectedContains != "" && strings.Contains(query, h.rowsAffectedContains)
}

func (h *faultHook) badColumn(query string) (int, driver.Value, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.scanContains == "" || !strings.Contains(query, h.scanContains) {
		return 0, nil, false
	}

	return h.scanCol, h.scanVal, true
}

func (h *faultHook) commitFails() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failCommit
}

func (h *faultHook) beginFails() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failBegin
}

// driven is the error a matched call returns.
func (h *faultHook) driven() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.forced != nil {
		return h.forced
	}

	return errFault
}

// faultConnector opens a pq connection and wraps it. The store uses
// database/sql, so the hook sits on the driver the same way a pgx hook
// would sit on a pgx connection.
type faultConnector struct {
	inner *pq.Connector
	hook  *faultHook
}

func (c *faultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}

	return &faultConn{Conn: raw, hook: c.hook}, nil
}

func (c *faultConnector) Driver() driver.Driver { return c.inner.Driver() }

type faultConn struct {
	driver.Conn
	hook *faultHook
}

func (c *faultConn) Ping(ctx context.Context) error {
	return c.Conn.(driver.Pinger).Ping(ctx)
}

func (c *faultConn) ResetSession(ctx context.Context) error {
	return c.Conn.(driver.SessionResetter).ResetSession(ctx)
}

func (c *faultConn) IsValid() bool {
	return c.Conn.(driver.Validator).IsValid()
}

func (c *faultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.hook.beginFails() {
		return nil, errFault
	}

	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}

	return &faultTx{Tx: tx, hook: c.hook}, nil
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.hook.exec(ctx, c.Conn.(driver.ExecerContext), query, args)
}

func (c *faultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.hook.query(ctx, c.Conn.(driver.QueryerContext), query, args)
}

type faultTx struct {
	driver.Tx
	hook *faultHook
}

func (t *faultTx) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := t.Tx.(driver.ExecerContext)
	if !ok {
		return nil, errors.New("fault driver: transaction has no ExecContext")
	}

	return t.hook.exec(ctx, execer, query, args)
}

func (t *faultTx) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := t.Tx.(driver.QueryerContext)
	if !ok {
		return nil, errors.New("fault driver: transaction has no QueryContext")
	}

	return t.hook.query(ctx, queryer, query, args)
}

// Commit returns the fault after it aborts the transaction. A commit
// that fails must not leave the connection inside the open transaction.
func (t *faultTx) Commit() error {
	if !t.hook.commitFails() {
		return t.Tx.Commit()
	}

	if err := t.Tx.Rollback(); err != nil {
		return err
	}

	return errFault
}

func (h *faultHook) exec(ctx context.Context, execer driver.ExecerContext, query string, args []driver.NamedValue) (driver.Result, error) {
	if h.rejectExec(query) {
		return nil, h.driven()
	}

	res, err := execer.ExecContext(ctx, query, args)
	if err != nil {
		return nil, err
	}

	if h.failRows(query) {
		return rowsAffectedFault{Result: res}, nil
	}

	return res, nil
}

func (h *faultHook) query(ctx context.Context, queryer driver.QueryerContext, query string, args []driver.NamedValue) (driver.Rows, error) {
	if h.rejectQuery(query) {
		return nil, h.driven()
	}

	rows, err := queryer.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}

	if col, val, ok := h.badColumn(query); ok {
		return &badRows{Rows: rows, col: col, val: val}, nil
	}

	if h.failNext(query) {
		return &errRows{Rows: rows}, nil
	}

	return rows, nil
}

// badRows replaces one column of the first row, so Scan fails.
type badRows struct {
	driver.Rows
	col  int
	val  driver.Value
	done bool
}

func (r *badRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err != nil || r.done {
		return err
	}

	if r.col >= 0 && r.col < len(dest) {
		dest[r.col] = r.val
		r.done = true
	}

	return nil
}

// rowsAffectedFault makes RowsAffected fail after the statement ran.
type rowsAffectedFault struct{ driver.Result }

func (rowsAffectedFault) RowsAffected() (int64, error) { return 0, errFault }

// faultStore is a private schema behind the fault driver.
func faultStore(t *testing.T, hook *faultHook) *Store {
	t.Helper()
	dsn := moveTestDSN()
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root, err := New(ctx, dsn, Options{})
	if err != nil || root.Ping(ctx) != nil {
		t.Skipf("no Postgres reachable: %v", err)
	}

	schema := "ft_" + strings.ReplaceAll(newTestUUID(t), "-", "")[:24]
	if _, err := root.db.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		if _, err := root.db.ExecContext(dropCtx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}

		_ = root.Close()
	})

	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}

	connector, err := pq.NewConnector(dsn + separator + "options=-csearch_path%3D" + schema)
	if err != nil {
		t.Fatal(err)
	}

	db := sql.OpenDB(&faultConnector{inner: connector, hook: hook})
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	s := &Store{db: db}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	return s
}

// faultWorld is one tenant, one seat, and one live read grant.
func faultWorld(t *testing.T, hook *faultHook) (*fixture, string, Membership) {
	t.Helper()
	s := faultStore(t, hook)
	f := &fixture{t: t, store: s, ctx: context.Background(), node: "group-a"}
	if err := s.Register(f.ctx, cluster.Node{ID: f.node, BaseURL: "http://member"}); err != nil {
		t.Fatal(err)
	}

	tn := f.tenant("acme", "")
	m := f.seat("ada", tn.ID)
	owner := m.ID
	f.pin(pinSpec{namespace: "pins", tenantID: tn.ID, owner: &owner})
	f.grant(m.ID, "pins", "read")
	return f, tn.ID, m
}

func TestDeleteGrantShareLockError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.execContains = "namespace = $1 FOR SHARE"
	removed, err := f.store.DeleteGrant(f.ctx, m.ID, "pins")
	if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete grant") {
		t.Fatalf("removed=%v err=%v", removed, err)
	}

	access, err := f.store.GrantFor(f.ctx, m.ID, "pins")
	if err != nil || access != "read" {
		t.Fatalf("grant after a failed lock: %q %v", access, err)
	}
}

func TestDeleteGrantCommitError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.failCommit = true
	removed, err := f.store.DeleteGrant(f.ctx, m.ID, "pins")
	if removed || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete grant") {
		t.Fatalf("removed=%v err=%v", removed, err)
	}

	access, err := f.store.GrantFor(f.ctx, m.ID, "pins")
	if err != nil || access != "read" {
		t.Fatalf("grant after a failed commit: %q %v", access, err)
	}
}

func TestListGrantsScanError(t *testing.T) {
	hook := &faultHook{}
	f, tenantID, _ := faultWorld(t, hook)
	listed, err := f.store.ListGrants(f.ctx, tenantID)
	if err != nil || len(listed) != 1 {
		t.Fatalf("seed list: %d %v", len(listed), err)
	}

	hook.scanContains = "replaces_team"
	hook.scanCol = 5
	hook.scanVal = "not-a-time"
	listed, err = f.store.ListGrants(f.ctx, tenantID)
	if err == nil || listed != nil || !strings.Contains(err.Error(), "Scan") {
		t.Fatalf("list=%v err=%v", listed, err)
	}
}

func TestDeleteGrantsForNamespaceQueryError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.queryContains = "DELETE FROM statefs_grant WHERE namespace"
	removed, err := f.store.DeleteGrantsForNamespace(f.ctx, "pins")
	if removed != 0 || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "delete grants for namespace") {
		t.Fatalf("removed=%d err=%v", removed, err)
	}

	access, err := f.store.GrantFor(f.ctx, m.ID, "pins")
	if err != nil || access != "read" {
		t.Fatalf("grant after a failed delete: %q %v", access, err)
	}
}

func TestDeleteGrantsForNamespaceScanError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.scanContains = "DELETE FROM statefs_grant WHERE namespace"
	hook.scanCol = 0
	hook.scanVal = "not-a-count"
	removed, err := f.store.DeleteGrantsForNamespace(f.ctx, "pins")
	if removed != 0 || err == nil || !strings.Contains(err.Error(), "delete grants for namespace") {
		t.Fatalf("removed=%d err=%v", removed, err)
	}

	// The statement ran. The function could not read the count, so it
	// returns an error. The row is gone.
	access, err := f.store.GrantFor(f.ctx, m.ID, "pins")
	if err != nil || access != "" {
		t.Fatalf("grant after a count fault: %q %v", access, err)
	}
}

func TestUnpinTeamGrantDeleteError(t *testing.T) {
	hook := &faultHook{}
	f, _, _ := faultWorld(t, hook)
	hook.execContains = "DELETE FROM statefs_team_grant WHERE namespace IN"
	err := f.store.Unpin(f.ctx, "pins")
	if !errors.Is(err, errFault) || !strings.Contains(err.Error(), "unpin:") {
		t.Fatal(err)
	}

	if _, _, ok, err := f.store.NamespaceOwner(f.ctx, "pins"); err != nil || !ok {
		t.Fatalf("pin after a failed unpin: ok %v err %v", ok, err)
	}
}

func TestUnpinWithPendingDeletesTeamGrantError(t *testing.T) {
	hook := &faultHook{}
	f, _, _ := faultWorld(t, hook)
	hook.execContains = "DELETE FROM statefs_team_grant WHERE namespace = $1"
	_, err := f.store.UnpinWithPendingDeletes(f.ctx, "pins", f.node, nil)
	if !errors.Is(err, errFault) || !strings.Contains(err.Error(), "team grants") {
		t.Fatal(err)
	}

	if _, _, ok, err := f.store.NamespaceOwner(f.ctx, "pins"); err != nil || !ok {
		t.Fatalf("pin after a rolled-back unpin: ok %v err %v", ok, err)
	}
}

func TestRepinTeamGrantUpdateError(t *testing.T) {
	hook := &faultHook{}
	f, tn, m := faultWorld(t, hook)
	if err := f.store.Register(f.ctx, cluster.Node{ID: "group-b", BaseURL: "http://member-b"}); err != nil {
		t.Fatal(err)
	}

	team := f.makeTeam(tn, "reviewers")
	f.addToTeam(team, tn, m.ID)
	f.teamGrant(team, "pins", cluster.GrantWrite, []string{"post.decision"})
	before := pinIncarnationOf(t, f, "pins")
	hook.execContains = "UPDATE statefs_team_grant"
	err := f.store.Repin(f.ctx, "pins", "group-b")
	if !errors.Is(err, errFault) || !strings.Contains(err.Error(), "repin team grants") {
		t.Fatal(err)
	}

	if pinIncarnationOf(t, f, "pins") != before {
		t.Fatal("a failed repin changed the incarnation")
	}

	if grantIncarnationOf(t, f, m.ID, "pins") != before {
		t.Fatal("a failed repin moved the direct grant")
	}

	var teamInc string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_team_grant WHERE team_id = $1 AND namespace = 'pins'`, team).Scan(&teamInc); err != nil {
		t.Fatal(err)
	}

	if teamInc != before {
		t.Fatal("a failed repin moved the team grant")
	}
}

func TestGrantStoredRowsAffectedError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.rowsAffectedContains = "INSERT INTO statefs_grant"
	err := f.store.UpsertGrant(f.ctx, m.ID, "pins", "write", nil)
	if !errors.Is(err, errFault) || !strings.Contains(err.Error(), "upsert grant") {
		t.Fatal(err)
	}
}

func TestTenantGrantCountsScanError(t *testing.T) {
	hook := &faultHook{}
	f, tenantID, m := faultWorld(t, hook)
	counts, err := f.store.TenantGrantCounts(f.ctx, tenantID)
	if err != nil || counts[m.ID]["read"] != 1 {
		t.Fatalf("seed counts: %v %v", counts, err)
	}

	hook.scanContains = "statefs_effective_grant"
	hook.scanCol = 2
	hook.scanVal = "nope"
	counts, err = f.store.TenantGrantCounts(f.ctx, tenantID)
	if err == nil || counts != nil || !strings.Contains(err.Error(), "grant counts") || !strings.Contains(err.Error(), "Scan") {
		t.Fatalf("counts=%v err=%v", counts, err)
	}
}

func TestSponsorOfQueryError(t *testing.T) {
	hook := &faultHook{}
	f, _, m := faultWorld(t, hook)
	hook.queryContains = "m.sponsor_id"
	sponsor, access, err := f.store.SponsorOf(f.ctx, m.ID)
	if sponsor != "" || access != "" || !errors.Is(err, errFault) || !strings.Contains(err.Error(), "sponsor lookup") {
		t.Fatalf("sponsor=%q access=%q err=%v", sponsor, access, err)
	}
}
