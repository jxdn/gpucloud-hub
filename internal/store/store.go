// Package store is the hub's SQLite persistence layer (spec 09 §6).
//
// All SQL lives here, so another database can replace SQLite later (ADR 0001, M4).
// Methods are available on both *Store (each call is its own statement or
// transaction) and *Tx (inside Store.InTx, so several calls commit together).
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// FileName is the database file inside HUB_DATA_DIR.
const FileName = "hub.db"

// Errors returned by store methods. Check them with errors.Is.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// timeFormat is fixed width (always 6 fractional digits, always UTC "Z"),
// so timestamps stored as TEXT sort correctly.
const timeFormat = "2006-01-02T15:04:05.000000Z07:00"

// timeResolution is the precision timeFormat keeps.
const timeResolution = time.Microsecond

// dbtx is what *sql.DB and *sql.Tx have in common.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ops holds the store methods. Store and Tx both embed it, so every method
// works directly or inside a transaction.
type ops struct {
	db    dbtx
	now   func() time.Time
	store *Store // set outside a transaction
	tx    *Tx    // set inside a transaction
}

// Store is an open hub database.
type Store struct {
	ops
	sqlDB  *sql.DB
	notify func(clusterID string)
}

// Tx is a transaction started by Store.InTx.
type Tx struct {
	ops
	changed map[string]struct{} // clusters whose desired state changed
}

// Option configures Open.
type Option func(*Store)

// WithClock replaces time.Now, for tests.
func WithClock(now func() time.Time) Option {
	return func(s *Store) { s.now = now }
}

// WithChangeNotifier sets the function called, after commit, for each cluster
// whose desired state changed (an endpoint was created or marked for deletion).
// The hub passes the long-poll notifier here (spec 09 §6.5, §9.2).
func WithChangeNotifier(fn func(clusterID string)) Option {
	return func(s *Store) { s.notify = fn }
}

// Open opens (creating if needed) dataDir/hub.db and applies pending migrations.
func Open(ctx context.Context, dataDir string, opts ...Option) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}
	path := filepath.Join(dataDir, FileName)
	// Spec 09 §6.1: WAL, a busy timeout, and foreign keys (needed for ON DELETE CASCADE).
	// _txlock=immediate: transactions take the write lock at BEGIN, so
	// read-then-write checks such as the last-admin guard stay correct even if
	// the connection pool ever grows beyond one.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	// One connection: no SQLite write contention, and plenty for MVP-1.
	db.SetMaxOpenConns(1)

	s := &Store{sqlDB: db, notify: func(string) {}}
	s.ops = ops{db: db, now: time.Now, store: s}
	for _, o := range opts {
		o(s)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := s.migrate(ctx, migrationsFS); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.sqlDB.Close() }

// Ping checks the database is usable (for /readyz).
func (s *Store) Ping(ctx context.Context) error { return s.sqlDB.PingContext(ctx) }

// InTx runs fn in one transaction. It commits if fn returns nil and rolls back
// otherwise. Inside fn use only tx: calling methods on s would wait for the
// single connection that tx holds, and deadlock.
//
// Change notifications for the clusters fn touched are sent after commit.
func (s *Store) InTx(ctx context.Context, fn func(tx *Tx) error) error {
	sqlTx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	tx := &Tx{changed: make(map[string]struct{})}
	tx.ops = ops{db: sqlTx, now: s.now, tx: tx}

	committed := false
	defer func() {
		if !committed { // fn failed or panicked: free the connection
			_ = sqlTx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	committed = true
	ids := make([]string, 0, len(tx.changed))
	for id := range tx.changed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s.notify(id)
	}
	return nil
}

// atomic runs fn in the current transaction, or in a new one outside a transaction.
func (o ops) atomic(ctx context.Context, fn func(tx *Tx) error) error {
	if o.tx != nil {
		return fn(o.tx)
	}
	return o.store.InTx(ctx, fn)
}

// markChanged queues a change notification. Only valid inside a transaction.
func (t *Tx) markChanged(clusterID string) { t.changed[clusterID] = struct{}{} }

// ---------- migrations (spec 09 §6.2) ----------

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	paths, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	var ms []migration
	seen := make(map[int]string)
	for _, p := range paths {
		name := filepath.Base(p)
		prefix, _, ok := strings.Cut(name, "_")
		v, err := strconv.Atoi(prefix)
		if !ok || err != nil || v < 1 {
			return nil, fmt.Errorf("store: migration %q: name must be NNNN_description.sql", name)
		}
		if other, dup := seen[v]; dup {
			return nil, fmt.Errorf("store: migrations %q and %q have the same version", other, name)
		}
		seen[v] = name
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, name: name, sql: string(b)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	return ms, nil
}

// migrate applies every migration not yet in schema_migrations, each in its own transaction.
func (s *Store) migrate(ctx context.Context, fsys fs.FS) error {
	ms, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("store: read schema_migrations: %w", err)
	}
	maxApplied := 0
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return err
		}
		applied[v] = true
		maxApplied = max(maxApplied, v)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ms) > 0 && maxApplied > ms[len(ms)-1].version {
		return fmt.Errorf("store: database schema version %d is newer than this hub supports (%d); use a newer hub",
			maxApplied, ms[len(ms)-1].version)
	}

	for _, m := range ms {
		if applied[m.version] {
			continue
		}
		tx, err := s.sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, formatTime(s.now())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %s: %w", m.name, err)
		}
	}
	return nil
}

// ---------- helpers ----------

func formatTime(t time.Time) string { return t.UTC().Format(timeFormat) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: bad timestamp %q: %w", s, err)
	}
	return t.UTC(), nil
}

// parseOptionalTime parses a nullable timestamp column; NULL is nil.
func parseOptionalTime(s sql.NullString) (*time.Time, error) {
	if !s.Valid {
		return nil, nil
	}
	t, err := parseTime(s.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// isUniqueViolation reports whether err is a UNIQUE or PRIMARY KEY constraint failure.
func isUniqueViolation(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code()
	return code == sqlite3.SQLITE_CONSTRAINT_UNIQUE || code == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY
}

// expectOne turns "no row affected" into ErrNotFound.
func expectOne(res sql.Result, what, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("store: %s %s: %w", what, id, ErrNotFound)
	}
	return nil
}

// rowScanner is *sql.Row or *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}
