package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

// Restarting on an auth-era database applies nothing twice (0002 has ALTER
// TABLE ADD COLUMN, which would fail if re-run) and keeps every auth row.
func TestAuthMigrationReopenIsIdempotent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	require.NoError(t, err)
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	_, err = s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("sess"), UserID: u.ID, MaxAge: time.Hour})
	require.NoError(t, err)
	_, err = s.CreateAPIToken(ctx, NewAPIToken{ID: ids.NewAPITokenID(), UserID: u.ID, Name: "cli", Prefix: "p", TokenHash: ids.HashToken("tok"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = s.AddEvent(ctx, api.Event{Type: EventAuthLogout, Message: "x", Actor: "local:admin", IP: "192.0.2.1"})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	for range 3 {
		s, err = Open(ctx, dir)
		require.NoError(t, err)
		var n int
		require.NoError(t, s.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n))
		require.Equal(t, numMigrations, n)
		_, err = s.GetUser(ctx, u.ID)
		require.NoError(t, err)
		_, err = s.GetSession(ctx, ids.HashToken("sess"), time.Hour)
		require.NoError(t, err)
		_, err = s.GetAPITokenByHash(ctx, ids.HashToken("tok"))
		require.NoError(t, err)
		evs, err := s.ListEvents(ctx, EventFilter{Type: EventAuthLogout})
		require.NoError(t, err)
		require.Len(t, evs, 1)
		require.Equal(t, "local:admin", evs[0].Actor)
		require.Equal(t, "192.0.2.1", evs[0].IP)
		require.NoError(t, s.Close())
	}
}

// Sessions are stored by hash only: no column holds anything but the hash
// the caller passed, and the hash is the primary key.
func TestSessionAndTokenRowsHoldOnlyHashes(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	sessHash, tokHash := ids.HashToken("raw-session"), ids.HashToken("raw-token")
	_, err := s.CreateSession(ctx, NewSession{IDHash: sessHash, UserID: u.ID, MaxAge: time.Hour})
	require.NoError(t, err)
	_, err = s.CreateAPIToken(ctx, NewAPIToken{ID: ids.NewAPITokenID(), UserID: u.ID, Name: "cli", Prefix: "abc", TokenHash: tokHash, TTL: time.Hour})
	require.NoError(t, err)

	rows, err := s.sqlDB.QueryContext(ctx, `SELECT * FROM sessions UNION ALL SELECT id, user_id, name, prefix, token_hash, expires_at, created_at FROM api_tokens`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	require.NoError(t, err)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		for _, v := range vals {
			if b, ok := v.(string); ok {
				require.NotContains(t, b, "raw-session")
				require.NotContains(t, b, "raw-token")
			}
		}
	}
	require.NoError(t, rows.Err())
}
