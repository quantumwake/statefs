// store.go is the provider's user store: the people who may sign in,
// kept in a SQLite file (a pure-Go driver, modernc.org/sqlite, so the
// binary still builds with CGO_ENABLED=0) so they survive a restart.
//
// One row per user:
//
//	username       unique, lower-case, usernameRe (also the seat-safe name)
//	email          unique, lower-case; the id_token's email claim
//	password_hash  bcrypt; never leaves this file (User has no field for it)
//	subject        the id_token's user claim ("" = StableSubject(username))
//	firm, scope    the firm and scope claims ("" scope = "openid" plus the
//	               provider's LoginScope)
//	groups, claims the groups claim and extra string claims (JSON)
//	origin         how the row came: "signup", "seed", "cli" or "admin"
//	created_at     unix seconds
//	given_name,    optional first and last name; the id_token's
//	family_name    given_name, family_name and name claims when set
//	               (added 2026-11-30; migrateUsers adds them to an
//	               existing file)
//
// Rows come from four places: the sign-up page (signup.go, only with
// -allow-signup), the seed file (SeedStore, every start, idempotent), the
// `statefs-localdev-idp user add|list|remove` subcommand, which opens the
// same file while the server runs (SQLite's file lock serializes the two;
// busy_timeout waits out a short overlap), and the admin page (admin.go,
// only with -dev-admin).
//
// A password hash leaves this file in one place only: the admin page's
// seed export (ListWithHashes), so an exported seed.json signs its users in with
// the passwords they already have. It is a bcrypt hash, never a password.
//
// Authenticate answers the same ErrBadCredentials for an unknown username
// and for a wrong password, and spends a bcrypt comparison on both, so
// neither the answer nor its timing says which names exist.
package localdevidp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite" // the pure-Go SQLite driver ("sqlite")
)

// UsernameRule says in plain words what usernameRe allows. The sign-up
// page shows it under the username field and with a refused name.
const UsernameRule = "a username is 1 to 63 characters: letters, digits, '.', '_' and '-'; start with a letter or digit"

// Password and store limits. bcrypt reads at most 72 bytes, so a longer
// password is refused rather than silently cut.
const (
	MinPasswordLen = 8
	MaxPasswordLen = 72
	MaxSignups     = 10000 // the sign-up page refuses past this many users
	maxEmailLen    = 254
	maxNameLen     = 64
)

// Origins of a user row.
const (
	OriginSignup = "signup"
	OriginSeed   = "seed"
	OriginCLI    = "cli"
	OriginAdmin  = "admin"
)

var (
	// ErrBadCredentials is an unknown username or a wrong password: one
	// answer for both, so a sign-in never says which names exist.
	ErrBadCredentials = errors.New("unknown username or wrong password")
	ErrNoUser         = errors.New("no such user")
	ErrUsernameTaken  = errors.New("that username is taken: sign in instead, or pick another")
	ErrEmailTaken     = errors.New("that email already has an account")
	ErrPasswordPolicy = fmt.Errorf("a password is %d to %d bytes", MinPasswordLen, MaxPasswordLen)
	ErrBadEmail       = errors.New("an email is one address like ana@example.test, at most 254 characters")
	ErrBadUsername    = errors.New(UsernameRule)
	ErrBadName        = fmt.Errorf("a first or last name is at most %d printable characters", maxNameLen)
	ErrBadHash        = errors.New("password_hash is not a bcrypt hash")
)

// User is one row, without its password hash.
type User struct {
	Username  string
	Email     string
	Subject   string            // the user claim; "" = StableSubject(Username)
	Firm      string            // "" = no firm claim
	Scope     string            // "" = "openid" plus the provider's LoginScope
	Groups    []string          // nil = no groups claim
	Claims    map[string]string // extra string claims
	Origin    string
	CreatedAt time.Time

	// GivenName and FamilyName are the person's optional first and last
	// name: the id_token's given_name and family_name, and together its
	// name. "" = not given.
	GivenName  string
	FamilyName string
}

// FullName is "given family", either alone, or "".
func (u User) FullName() string {
	return strings.TrimSpace(u.GivenName + " " + u.FamilyName)
}

// Store is the SQLite user store. One connection: SQLite serializes
// writers anyway, and one connection keeps ":memory:" a single database.
type Store struct {
	db   *sql.DB
	path string // the -db file, or ":memory:"
	cost int    // bcrypt cost (tests lower it)

	dummyOnce sync.Once
	dummy     []byte // a hash to compare an unknown username against
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
	username      TEXT PRIMARY KEY,
	email         TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	subject       TEXT NOT NULL DEFAULT '',
	firm          TEXT NOT NULL DEFAULT '',
	scope         TEXT NOT NULL DEFAULT '',
	groups        TEXT,
	claims        TEXT NOT NULL DEFAULT '{}',
	origin        TEXT NOT NULL,
	created_at    INTEGER NOT NULL,
	given_name    TEXT NOT NULL DEFAULT '',
	family_name   TEXT NOT NULL DEFAULT ''
)`

// addedColumns are the columns added to users after its first release,
// each with its definition: migrateUsers adds the ones an existing file
// lacks (SQLite has no ADD COLUMN IF NOT EXISTS).
var addedColumns = []struct{ name, def string }{
	{"given_name", "TEXT NOT NULL DEFAULT ''"},
	{"family_name", "TEXT NOT NULL DEFAULT ''"},
}

// migrateUsers brings an existing users table to the current columns;
// existing rows keep everything and read the new columns as ”.
func migrateUsers(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('users')`)
	if err != nil {
		return err
	}

	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}

		have[name] = true
	}

	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range addedColumns {
		if have[c.name] {
			continue
		}

		if _, err := db.Exec(`ALTER TABLE users ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
			return err
		}
	}

	return nil
}

// OpenStore opens (creating when absent) the user store at path. A new
// file is created 0600; an existing one its group or others may access is
// refused, like the -key-file. ":memory:" is a throwaway store (tests).
func OpenStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("localdevidp: the user store needs a path (-db)")
	}

	if err := ensureStoreFile(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("localdevidp: open %s: %w", path, err)
	}

	db.SetMaxOpenConns(1)
	for _, stmt := range []string{"PRAGMA busy_timeout = 5000", "PRAGMA journal_mode = WAL", "PRAGMA temp_store = MEMORY", schema} {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("localdevidp: %s: %w", path, err)
		}
	}

	if err := migrateUsers(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("localdevidp: %s: migrate: %w", path, err)
	}

	return &Store{db: db, path: path, cost: bcrypt.DefaultCost}, nil
}

// ensureStoreFile creates path 0600 when absent (SQLite gives its journal
// files the database file's mode) and refuses one others may read.
func ensureStoreFile(path string) error {
	if path == ":memory:" {
		return nil
	}

	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if cerr != nil {
			return fmt.Errorf("localdevidp: create user store: %w", cerr)
		}

		return f.Close()
	}

	if err != nil {
		return fmt.Errorf("localdevidp: user store: %w", err)
	}

	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("localdevidp: user store %s is mode %04o; it must be the owner's alone (chmod 600)", path, info.Mode().Perm())
	}

	return nil
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// Path answers the store's file, or ":memory:" for a store that lives
// only in this process.
func (s *Store) Path() string { return s.path }

// checkPassword holds a password to the policy.
func checkPassword(password string) error {
	if len(password) < MinPasswordLen || len(password) > MaxPasswordLen {
		return ErrPasswordPolicy
	}

	return nil
}

// validEmail answers whether e (already lower-cased and trimmed) is a
// plausible single address: local@domain.tld, no spaces or brackets.
func validEmail(e string) bool {
	if e == "" || len(e) > maxEmailLen || strings.ContainsAny(e, " \t\r\n<>\"(),;:[]\\") {
		return false
	}

	local, domain, ok := strings.Cut(e, "@")
	if !ok || local == "" || strings.Contains(domain, "@") {
		return false
	}

	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}

	return true
}

// validName answers whether n (trimmed) is an acceptable first or last
// name: empty, or at most maxNameLen printable characters.
func validName(n string) bool {
	if utf8.RuneCountInString(n) > maxNameLen || !utf8.ValidString(n) {
		return false
	}

	for _, r := range n {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}

	return true
}

// normalize lower-cases and checks a user's username and email, and trims
// and checks its names.
func (u *User) normalize() error {
	u.Username = strings.ToLower(strings.TrimSpace(u.Username))
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	u.GivenName = strings.TrimSpace(u.GivenName)
	u.FamilyName = strings.TrimSpace(u.FamilyName)
	if !usernameRe.MatchString(u.Username) {
		return ErrBadUsername
	}

	if !validEmail(u.Email) {
		return ErrBadEmail
	}

	if !validName(u.GivenName) || !validName(u.FamilyName) {
		return ErrBadName
	}

	return nil
}

// Create adds a new user. A taken username or email is ErrUsernameTaken
// or ErrEmailTaken.
func (s *Store) Create(ctx context.Context, u User, password string) error {
	if err := u.normalize(); err != nil {
		return err
	}

	if err := checkPassword(password); err != nil {
		return err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return fmt.Errorf("localdevidp: hash: %w", err)
	}

	return s.insert(ctx, u, hash, time.Now())
}

func (s *Store) insert(ctx context.Context, u User, hash []byte, created time.Time) error {
	groups, claims, err := encodeExtras(u)
	if err != nil {
		return err
	}

	_, err = s.db.ExecContext(ctx, `INSERT INTO users (username, email, password_hash, subject, firm, scope, groups, claims, origin, created_at, given_name, family_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.Username, u.Email, string(hash), u.Subject, u.Firm, u.Scope, groups, claims, u.Origin, created.Unix(), u.GivenName, u.FamilyName)
	return uniqueErr(err)
}

// uniqueErr names which unique column a failed insert or update hit.
func uniqueErr(err error) error {
	if err == nil {
		return nil
	}

	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed: users.username") {
		return ErrUsernameTaken
	}

	if strings.Contains(msg, "UNIQUE constraint failed: users.email") {
		return ErrEmailTaken
	}

	return fmt.Errorf("localdevidp: user store: %w", err)
}

func encodeExtras(u User) (any, string, error) {
	claims := u.Claims
	if claims == nil {
		claims = map[string]string{}
	}

	cb, err := json.Marshal(claims)
	if err != nil {
		return nil, "", err
	}

	if u.Groups == nil {
		return nil, string(cb), nil
	}

	gb, err := json.Marshal(u.Groups)
	if err != nil {
		return nil, "", err
	}

	return string(gb), string(cb), nil
}

// Put makes the row for u.Username say u and password, creating it when
// absent: the seed file's path, run on every start. The hash is kept when
// the password still matches it, so a re-seed changes nothing it need not.
func (s *Store) Put(ctx context.Context, u User, password string) error {
	if err := u.normalize(); err != nil {
		return err
	}

	if err := checkPassword(password); err != nil {
		return err
	}

	var old string
	err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE username = ?`, u.Username).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return s.Create(ctx, u, password)
	}

	if err != nil {
		return fmt.Errorf("localdevidp: user store: %w", err)
	}

	hash := []byte(old)
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		if hash, err = bcrypt.GenerateFromPassword([]byte(password), s.cost); err != nil {
			return fmt.Errorf("localdevidp: hash: %w", err)
		}
	}

	groups, claims, err := encodeExtras(u)
	if err != nil {
		return err
	}

	_, err = s.db.ExecContext(ctx, `UPDATE users SET email = ?, password_hash = ?, subject = ?, firm = ?, scope = ?, groups = ?, claims = ?, origin = ?,
		given_name = ?, family_name = ?
		WHERE username = ?`, u.Email, string(hash), u.Subject, u.Firm, u.Scope, groups, claims, u.Origin, u.GivenName, u.FamilyName, u.Username)
	return uniqueErr(err)
}

// Update rewrites the row of u.Username with u's fields. An empty password
// keeps the hash it has; any other is held to the policy and hashed. The
// origin and creation time stay as they were. No row is ErrNoUser.
func (s *Store) Update(ctx context.Context, u User, password string) error {
	if err := u.normalize(); err != nil {
		return err
	}

	if password != "" {
		return s.updateWithPassword(ctx, u, password)
	}

	groups, claims, err := encodeExtras(u)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `UPDATE users SET email = ?, subject = ?, firm = ?, scope = ?, groups = ?, claims = ?,
		given_name = ?, family_name = ? WHERE username = ?`,
		u.Email, u.Subject, u.Firm, u.Scope, groups, claims, u.GivenName, u.FamilyName, u.Username)
	return oneRow(res, uniqueErr(err))
}

func (s *Store) updateWithPassword(ctx context.Context, u User, password string) error {
	if err := checkPassword(password); err != nil {
		return err
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return fmt.Errorf("localdevidp: hash: %w", err)
	}

	groups, claims, err := encodeExtras(u)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `UPDATE users SET email = ?, password_hash = ?, subject = ?, firm = ?, scope = ?, groups = ?,
		claims = ?, given_name = ?, family_name = ? WHERE username = ?`,
		u.Email, string(hash), u.Subject, u.Firm, u.Scope, groups, claims, u.GivenName, u.FamilyName, u.Username)
	return oneRow(res, uniqueErr(err))
}

// oneRow turns an UPDATE that touched no row into ErrNoUser.
func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNoUser
	}

	return nil
}

// PutHash is Put with a bcrypt hash in place of the password: the path of
// a seed user that carries password_hash (an exported seed.json). A hash
// bcrypt cannot read is refused.
func (s *Store) PutHash(ctx context.Context, u User, hash string) error {
	if err := u.normalize(); err != nil {
		return err
	}

	if _, err := bcrypt.Cost([]byte(hash)); err != nil {
		return ErrBadHash
	}

	groups, claims, err := encodeExtras(u)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `UPDATE users SET email = ?, password_hash = ?, subject = ?, firm = ?, scope = ?, groups = ?,
		claims = ?, origin = ?, given_name = ?, family_name = ? WHERE username = ?`,
		u.Email, hash, u.Subject, u.Firm, u.Scope, groups, claims, u.Origin, u.GivenName, u.FamilyName, u.Username)
	err = oneRow(res, uniqueErr(err))
	if !errors.Is(err, ErrNoUser) {
		return err
	}

	return s.insert(ctx, u, []byte(hash), time.Now())
}

// ListWithHashes answers every user and its bcrypt hash (by username) in
// one query, so the two always agree: the seed export's one use
// (admin.go). Nothing else reads a hash out of the store.
func (s *Store) ListWithHashes(ctx context.Context) ([]User, map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+`, password_hash FROM users ORDER BY username`)
	if err != nil {
		return nil, nil, fmt.Errorf("localdevidp: user store: %w", err)
	}

	defer rows.Close()
	var users []User
	hashes := map[string]string{}
	for rows.Next() {
		var hash string
		u, err := scanUser(rows, &hash)
		if err != nil {
			return nil, nil, err
		}

		users = append(users, u)
		hashes[u.Username] = hash
	}

	return users, hashes, rows.Err()
}

// RemoveAll deletes every user (the admin page's reset, before it seeds
// the store again).
func (s *Store) RemoveAll(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM users`); err != nil {
		return fmt.Errorf("localdevidp: user store: %w", err)
	}

	return nil
}

const userColumns = `username, email, subject, firm, scope, groups, claims, origin, created_at, given_name, family_name`

type rowScanner interface{ Scan(dest ...any) error }

func scanUser(row rowScanner, extra ...any) (User, error) {
	var (
		u       User
		groups  sql.NullString
		claims  string
		created int64
	)
	dest := append([]any{&u.Username, &u.Email, &u.Subject, &u.Firm, &u.Scope, &groups, &claims, &u.Origin, &created, &u.GivenName, &u.FamilyName}, extra...)
	if err := row.Scan(dest...); err != nil {
		return User{}, err
	}

	u.CreatedAt = time.Unix(created, 0).UTC()
	if err := json.Unmarshal([]byte(claims), &u.Claims); err != nil {
		return User{}, fmt.Errorf("localdevidp: user %s: claims: %w", u.Username, err)
	}

	if !groups.Valid {
		return u, nil
	}

	if err := json.Unmarshal([]byte(groups.String), &u.Groups); err != nil {
		return User{}, fmt.Errorf("localdevidp: user %s: groups: %w", u.Username, err)
	}

	return u, nil
}

// Get answers the user named username, or ErrNoUser.
func (s *Store) Get(ctx context.Context, username string) (User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE username = ?`, strings.ToLower(username))
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNoUser
	}

	return u, err
}

// GetByEmail answers the user whose email is email (any case), or
// ErrNoUser. Emails are unique, so at most one row matches.
func (s *Store) GetByEmail(ctx context.Context, email string) (User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE email = ?`, strings.ToLower(strings.TrimSpace(email)))
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNoUser
	}

	return u, err
}

// Authenticate answers the user when password is theirs, and
// ErrBadCredentials both when it is not and when no such user exists.
func (s *Store) Authenticate(ctx context.Context, username, password string) (User, error) {
	var hash string
	row := s.db.QueryRowContext(ctx, `SELECT `+userColumns+`, password_hash FROM users WHERE username = ?`, strings.ToLower(username))
	u, err := scanUser(row, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(s.dummyHash(), []byte(password)) // the same work as a wrong password
		return User{}, ErrBadCredentials
	}

	if err != nil {
		return User{}, err
	}

	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return User{}, ErrBadCredentials
	}

	return u, nil
}

func (s *Store) dummyHash() []byte {
	s.dummyOnce.Do(func() {
		s.dummy, _ = bcrypt.GenerateFromPassword([]byte("statefs-localdev-idp: no such user"), s.cost)
	})

	return s.dummy
}

// List answers every user, by username. It never reads a hash.
func (s *Store) List(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+` FROM users ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("localdevidp: user store: %w", err)
	}

	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, u)
	}

	return out, rows.Err()
}

// Count answers how many users there are.
func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

// Remove deletes the user named username, or answers ErrNoUser.
func (s *Store) Remove(ctx context.Context, username string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE username = ?`, strings.ToLower(username))
	if err != nil {
		return fmt.Errorf("localdevidp: user store: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}

	if n == 0 {
		return ErrNoUser
	}

	return nil
}

// SeedStore writes every seed user that carries a password (or a bcrypt
// password_hash, as the admin page's export writes) into s (Put or PutHash:
// idempotent, so it runs on every start). The username is the seed key;
// the seed's user field becomes the subject, its claims.email (or
// <username>@emailDomain) the email. A seed user with neither could never
// sign in, so it is refused here, and so is one with both; the seed file
// still serves -mint -name and the mint form, which ask no password.
func SeedStore(ctx context.Context, s *Store, seed map[string]SeedUser, emailDomain string) error {
	if emailDomain == "" {
		emailDomain = DefaultEmailDomain
	}

	names := make([]string, 0, len(seed))
	for k := range seed {
		names = append(names, k)
	}

	sort.Strings(names)
	for _, name := range names {
		if err := seedOne(ctx, s, name, seed[name], emailDomain); err != nil {
			return fmt.Errorf("localdevidp: seed user %q: %w", name, err)
		}
	}

	return nil
}

func seedOne(ctx context.Context, s *Store, name string, su SeedUser, emailDomain string) error {
	if su.Password == "" && su.PasswordHash == "" {
		return errors.New("it has no password, so it could never sign in")
	}

	if su.Password != "" && su.PasswordHash != "" {
		return errors.New("give password or password_hash, not both")
	}

	email := su.Claims["email"]
	if email == "" {
		email = name + "@" + emailDomain
	}

	u := User{Username: name, Email: email, Subject: su.User, Firm: su.Firm, Scope: su.Scope,
		Groups: su.Groups, Claims: su.Claims, Origin: OriginSeed, GivenName: su.GivenName, FamilyName: su.FamilyName}
	if su.PasswordHash != "" {
		return s.PutHash(ctx, u, su.PasswordHash)
	}

	return s.Put(ctx, u, su.Password)
}
