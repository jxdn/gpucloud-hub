package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

// testClock is a clock that moves forward one second on every call.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

// notifications records change notifications.
type notifications struct {
	mu  sync.Mutex
	ids []string
}

func (n *notifications) Notify(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ids = append(n.ids, id)
}

func (n *notifications) Take() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := n.ids
	n.ids = nil
	return ids
}

type fixture struct {
	s     *Store
	dir   string
	notes *notifications
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), notes: &notifications{}}
	f.s = f.open(t)
	return f
}

func (f *fixture) open(t *testing.T) *Store {
	t.Helper()
	clock := &testClock{t: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)}
	s, err := Open(context.Background(), f.dir, WithClock(clock.Now), WithChangeNotifier(f.notes.Notify))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// numMigrations is the number of files in migrations/.
const numMigrations = 6

func TestOpenAppliesMigrations(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var n int
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n))
	require.Equal(t, numMigrations, n)
	for _, table := range []string{"clusters", "endpoints", "events", "users", "sessions", "api_tokens",
		"pods", "pod_gpu_intervals", "cluster_pod_settings", "pod_cluster_ops"} {
		require.NoError(t, f.s.sqlDB.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n))
		require.Equal(t, 1, n, "table %s", table)
	}

	info, err := os.Stat(f.dir)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(f.dir, FileName))
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestPragmas(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var fk int
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk))
	require.Equal(t, 1, fk, "foreign keys must be on, or ON DELETE CASCADE does nothing")
	var mode string
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode))
	require.Equal(t, "wal", mode)
	var timeout int
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout))
	require.Equal(t, 5000, timeout)
}

func TestReopenIsIdempotentAndKeepsData(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.s.CreateCluster(ctx, NewCluster{ID: "c-aaaaaaaaaa", Name: "edge-1", TokenHash: "h"})
	require.NoError(t, err)
	require.NoError(t, f.s.Close())

	// Restart twice: migrations must not run again or fail.
	for range 2 {
		s := f.open(t)
		var n int
		require.NoError(t, s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n))
		require.Equal(t, numMigrations, n)
		c, err := s.GetClusterByName(ctx, "edge-1")
		require.NoError(t, err)
		require.Equal(t, "c-aaaaaaaaaa", c.ID)
		require.NoError(t, s.Close())
	}
}

func TestMigrationsApplyOnlyMissingOnes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	fsys := fstest.MapFS{
		"migrations/0001_init.sql":         {Data: []byte(`this would fail if it ran again`)},
		"migrations/0002_auth.sql":         {Data: []byte(`this would fail if it ran again`)},
		"migrations/0003_version_skew.sql": {Data: []byte(`this would fail if it ran again`)},
		"migrations/0004_pods.sql":         {Data: []byte(`this would fail if it ran again`)},
		"migrations/0007_extra.sql":        {Data: []byte(`CREATE TABLE extra (x INTEGER); CREATE TABLE extra2 (y INTEGER);`)},
	}
	require.NoError(t, f.s.migrate(ctx, fsys))
	require.NoError(t, f.s.migrate(ctx, fsys))

	var n int
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n))
	require.Equal(t, numMigrations+1, n)
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE name IN ('extra', 'extra2')`).Scan(&n))
	require.Equal(t, 2, n, "every statement in a migration file runs")
}

func TestFailedMigrationRollsBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	fsys := fstest.MapFS{
		"migrations/0001_init.sql":         {Data: []byte(`-- already applied`)},
		"migrations/0002_auth.sql":         {Data: []byte(`-- already applied`)},
		"migrations/0003_version_skew.sql": {Data: []byte(`-- already applied`)},
		"migrations/0004_pods.sql":         {Data: []byte(`-- already applied`)},
		"migrations/0007_bad.sql":          {Data: []byte(`CREATE TABLE half (x INTEGER); NOT VALID SQL;`)},
	}
	err := f.s.migrate(ctx, fsys)
	require.ErrorContains(t, err, "0007_bad.sql")

	var n int
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n))
	require.Equal(t, numMigrations, n)
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE name = 'half'`).Scan(&n))
	require.Equal(t, 0, n, "a failed migration must leave nothing behind")
}

func TestNewerSchemaIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.s.sqlDB.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (99, 'x')`)
	require.NoError(t, err)
	require.NoError(t, f.s.Close())

	_, err = Open(ctx, f.dir)
	require.ErrorContains(t, err, "schema version 99 is newer")
}

func TestBadMigrationNames(t *testing.T) {
	for name, fsys := range map[string]fstest.MapFS{
		"no prefix": {"migrations/init.sql": {}},
		"zero":      {"migrations/0000_init.sql": {}},
		"duplicate": {"migrations/0001_a.sql": {}, "migrations/0001_b.sql": {}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadMigrations(fsys)
			require.Error(t, err)
		})
	}
}

func TestInTxRollsBackAndNotifiesOnlyAfterCommit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1")
	f.notes.Take()

	// Rolled back: no endpoint, no revision bump, no notification.
	err := f.s.InTx(ctx, func(tx *Tx) error {
		_, err := tx.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
		require.NoError(t, err)
		require.Empty(t, f.notes.Take(), "no notification before commit")
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, f.notes.Take())
	rev, err := f.s.DesiredRevision(ctx, c.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, rev)
	_, err = f.s.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.ErrorIs(t, err, ErrNotFound)

	// Committed: two changes in one cluster notify once.
	require.NoError(t, f.s.InTx(ctx, func(tx *Tx) error {
		if _, err := tx.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a")); err != nil {
			return err
		}
		_, err := tx.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "b"))
		return err
	}))
	require.Equal(t, []string{c.ID}, f.notes.Take())
	rev, err = f.s.DesiredRevision(ctx, c.ID)
	require.NoError(t, err)
	require.EqualValues(t, 3, rev)
}

func TestPingAndClosedStore(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	require.NoError(t, f.s.Ping(ctx))
	require.NoError(t, f.s.Close())

	// After Close every call fails cleanly instead of panicking.
	require.Error(t, f.s.Ping(ctx))
	_, err := f.s.ListClusters(ctx)
	require.Error(t, err)
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", "c-aaaaaaaaaa", "a"))
	require.Error(t, err)
	_, err = f.s.AddEvent(ctx, api.Event{Type: EventShellOpened})
	require.Error(t, err)
	require.Error(t, f.s.DeleteCluster(ctx, "c-aaaaaaaaaa"))
}

func TestConcurrentCreatesKeepRevisionsConsistent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1")

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			_, err := f.s.CreateEndpoint(ctx, newEndpoint(ids.NewEndpointID(), c.ID, fmt.Sprintf("ep-%d", i)))
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1+n, revision(t, f.s, c.ID), "every create bumps exactly once")
	list, err := f.s.ListEndpoints(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, list, n)
}

func TestInTxPanicReleasesConnection(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	require.Panics(t, func() {
		_ = f.s.InTx(ctx, func(tx *Tx) error {
			_, err := tx.CreateCluster(ctx, NewCluster{ID: "c-aaaaaaaaaa", Name: "edge-1", TokenHash: "h"})
			require.NoError(t, err)
			panic("boom")
		})
	})
	// With one connection, a leaked transaction would hang this call.
	_, err := f.s.GetClusterByName(ctx, "edge-1")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestSecret(t *testing.T) {
	st, _ := openManual(t)
	ctx := context.Background()
	a, err := st.Secret(ctx, "pod-links")
	require.NoError(t, err)
	require.Len(t, a, 32)
	again, err := st.Secret(ctx, "pod-links")
	require.NoError(t, err)
	require.Equal(t, a, again, "created once")
	other, err := st.Secret(ctx, "other")
	require.NoError(t, err)
	require.NotEqual(t, a, other)
}
