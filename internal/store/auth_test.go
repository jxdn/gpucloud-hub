package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

// manualClock only moves when the test says so, for expiry tests.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var authStart = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// openManual opens a store in a temp dir with a manual clock at authStart.
func openManual(t *testing.T) (*Store, *manualClock) {
	t.Helper()
	clock := &manualClock{t: authStart}
	s, err := Open(context.Background(), t.TempDir(), WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, clock
}

func mustUser(t *testing.T, s *Store, provider, username string, role api.Role) User {
	t.Helper()
	u, err := s.CreateUser(context.Background(), NewUser{
		ID: ids.NewUserID(), ProviderID: provider, Username: username, Role: role,
	})
	require.NoError(t, err)
	return u
}

func TestNumMigrationsMatchesFiles(t *testing.T) {
	ms, err := loadMigrations(migrationsFS)
	require.NoError(t, err)
	require.Len(t, ms, numMigrations)
}

// An existing MVP-1 database (0001 only, with data) upgrades in place.
func TestMigrationUpgrade0001To0002(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Build a database as a pre-auth hub would have left it.
	init0001, err := fs.ReadFile(migrationsFS, "migrations/0001_init.sql")
	require.NoError(t, err)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, FileName)+"?_pragma=foreign_keys(ON)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	old := &Store{sqlDB: db, notify: func(string) {}}
	old.ops = ops{db: db, now: time.Now, store: old}
	require.NoError(t, old.migrate(ctx, fstest.MapFS{"migrations/0001_init.sql": {Data: init0001}}))
	_, err = old.CreateCluster(ctx, NewCluster{ID: "c-aaaaaaaaaa", Name: "edge-1", TokenHash: "h"})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO events (cluster_id, type, message, created_at) VALUES (?, ?, ?, ?)`,
		"c-aaaaaaaaaa", EventClusterCreated, "cluster edge-1 created", formatTime(authStart))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// The new hub opens it and applies 0002.
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	var versions []int
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	require.NoError(t, err)
	for rows.Next() {
		var v int
		require.NoError(t, rows.Scan(&v))
		versions = append(versions, v)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []int{1, 2, 3, 4, 5, 6, 7}, versions)

	c, err := s.GetClusterByName(ctx, "edge-1")
	require.NoError(t, err)
	require.Equal(t, "c-aaaaaaaaaa", c.ID)

	evs, err := s.ListEvents(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	require.Equal(t, "cluster edge-1 created", evs[0].Message)
	require.Empty(t, evs[0].Actor, "old events get the column default")
	require.Empty(t, evs[0].IP)

	// The new tables work.
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	_, err = s.AddEvent(ctx, api.Event{Type: EventAuthBootstrapAdmin, Message: "x", Actor: ActorSystem})
	require.NoError(t, err)
	_, err = s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("s"), UserID: u.ID, MaxAge: time.Hour})
	require.NoError(t, err)
}
