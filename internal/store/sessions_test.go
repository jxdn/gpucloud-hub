package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

const (
	testIdle   = 8 * time.Hour
	testMaxAge = 24 * time.Hour
)

func mustSession(t *testing.T, s *Store, userID, id string) Session {
	t.Helper()
	sess, err := s.CreateSession(context.Background(), NewSession{
		IDHash: ids.HashToken(id), UserID: userID, IP: "192.0.2.10", UserAgent: "test-agent", MaxAge: testMaxAge,
	})
	require.NoError(t, err)
	return sess
}

func TestCreateAndGetSession(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)

	sess := mustSession(t, s, u.ID, "session-1")
	require.Equal(t, ids.HashToken("session-1"), sess.IDHash)
	require.Equal(t, u.ID, sess.UserID)
	require.Equal(t, authStart, sess.CreatedAt)
	require.Equal(t, authStart, sess.LastSeenAt)
	require.Equal(t, authStart.Add(testMaxAge), sess.ExpiresAt)
	require.Equal(t, "192.0.2.10", sess.IP)
	require.Equal(t, "test-agent", sess.UserAgent)

	got, err := s.GetSession(ctx, sess.IDHash, testIdle)
	require.NoError(t, err)
	require.Equal(t, sess, got)

	_, err = s.GetSession(ctx, ids.HashToken("unknown"), testIdle)
	require.ErrorIs(t, err, ErrNotFound)

	// Duplicate hash, unknown user, bad durations.
	_, err = s.CreateSession(ctx, NewSession{IDHash: sess.IDHash, UserID: u.ID, MaxAge: time.Hour})
	require.ErrorIs(t, err, ErrConflict)
	_, err = s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("x"), UserID: "u-zzzzzzzzzz", MaxAge: time.Hour})
	require.ErrorContains(t, err, "FOREIGN KEY")
	_, err = s.CreateSession(ctx, NewSession{IDHash: ids.HashToken("y"), UserID: u.ID})
	require.ErrorContains(t, err, "max age")
	_, err = s.GetSession(ctx, sess.IDHash, 0)
	require.ErrorContains(t, err, "idle timeout")
}

func TestSessionIdleExpiry(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	sess := mustSession(t, s, u.ID, "idle")

	clock.Advance(testIdle - time.Second)
	_, err := s.GetSession(ctx, sess.IDHash, testIdle)
	require.NoError(t, err, "just inside the idle timeout")

	clock.Advance(time.Second)
	_, err = s.GetSession(ctx, sess.IDHash, testIdle)
	require.ErrorIs(t, err, ErrNotFound, "idle for exactly the timeout")
}

func TestSessionTouchSlidesIdleTimeout(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	sess := mustSession(t, s, u.ID, "touch")

	// Within TouchInterval of the last write: no write.
	clock.Advance(TouchInterval - time.Second)
	wrote, err := s.TouchSession(ctx, sess.IDHash)
	require.NoError(t, err)
	require.False(t, wrote)

	clock.Advance(time.Second)
	wrote, err = s.TouchSession(ctx, sess.IDHash)
	require.NoError(t, err)
	require.True(t, wrote)
	got, err := s.GetSession(ctx, sess.IDHash, testIdle)
	require.NoError(t, err)
	require.Equal(t, authStart.Add(TouchInterval), got.LastSeenAt)

	// Activity keeps the session alive past the original idle deadline...
	clock.Advance(testIdle - time.Second)
	_, err = s.GetSession(ctx, sess.IDHash, testIdle)
	require.NoError(t, err)

	wrote, err = s.TouchSession(ctx, ids.HashToken("unknown"))
	require.NoError(t, err)
	require.False(t, wrote)
}

func TestSessionAbsoluteExpiry(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	sess := mustSession(t, s, u.ID, "absolute")

	// Stay active all day: touching never extends the absolute expiry.
	for clock.Now().Before(authStart.Add(testMaxAge - time.Hour)) {
		clock.Advance(time.Hour)
		_, err := s.TouchSession(ctx, sess.IDHash)
		require.NoError(t, err)
	}
	clock.Advance(time.Hour - time.Second)
	_, err := s.GetSession(ctx, sess.IDHash, testIdle)
	require.NoError(t, err, "one second before max age")

	clock.Advance(time.Second)
	_, err = s.GetSession(ctx, sess.IDHash, testIdle)
	require.ErrorIs(t, err, ErrNotFound, "at max age, even though recently active")
}

func TestDeleteSessions(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	alice := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	bob := mustUser(t, s, api.ProviderLocal, "bob", api.RoleViewer)
	a1 := mustSession(t, s, alice.ID, "a1")
	a2 := mustSession(t, s, alice.ID, "a2")
	a3 := mustSession(t, s, alice.ID, "a3")
	b1 := mustSession(t, s, bob.ID, "b1")

	// Logout.
	require.NoError(t, s.DeleteSession(ctx, a3.IDHash))
	require.ErrorIs(t, s.DeleteSession(ctx, a3.IDHash), ErrNotFound)

	// Password change: keep the current session.
	n, err := s.DeleteUserSessions(ctx, alice.ID, a1.IDHash)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = s.GetSession(ctx, a1.IDHash, testIdle)
	require.NoError(t, err)
	_, err = s.GetSession(ctx, a2.IDHash, testIdle)
	require.ErrorIs(t, err, ErrNotFound)

	// Disable: delete all.
	n, err = s.DeleteUserSessions(ctx, alice.ID, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = s.GetSession(ctx, a1.IDHash, testIdle)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = s.GetSession(ctx, b1.IDHash, testIdle)
	require.NoError(t, err, "other users' sessions are untouched")
}

func TestDeleteExpiredSessions(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)

	idle := mustSession(t, s, u.ID, "will-idle")      // never touched
	active := mustSession(t, s, u.ID, "stays-active") // touched below
	clock.Advance(testIdle - time.Hour)
	_, err := s.TouchSession(ctx, active.IDHash)
	require.NoError(t, err)
	clock.Advance(time.Hour)

	n, err := s.DeleteExpiredSessions(ctx, testIdle)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = s.GetSession(ctx, active.IDHash, testIdle)
	require.NoError(t, err)
	var rows int
	require.NoError(t, s.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE id_hash = ?`, idle.IDHash).Scan(&rows))
	require.Equal(t, 0, rows)

	// Absolute expiry: keep the remaining session active until max age.
	for clock.Now().Before(authStart.Add(testMaxAge)) {
		clock.Advance(time.Hour)
		_, err := s.TouchSession(ctx, active.IDHash)
		require.NoError(t, err)
	}
	n, err = s.DeleteExpiredSessions(ctx, testIdle)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	_, err = s.DeleteExpiredSessions(ctx, 0)
	require.ErrorContains(t, err, "idle timeout")
}
