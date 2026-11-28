package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

func newTestToken(userID, name, secret string, ttl time.Duration) NewAPIToken {
	return NewAPIToken{
		ID: ids.NewAPITokenID(), UserID: userID, Name: name,
		Prefix: "abcdefghijkl", TokenHash: ids.HashToken(secret), TTL: ttl,
	}
}

func TestCreateAndLookupToken(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)

	in := newTestToken(u.ID, "hubctl@laptop", "hub_pat_secret1", 90*24*time.Hour)
	tok, err := s.CreateAPIToken(ctx, in)
	require.NoError(t, err)
	require.Equal(t, in.ID, tok.ID)
	require.Equal(t, u.ID, tok.UserID)
	require.Equal(t, "hubctl@laptop", tok.Name)
	require.Equal(t, "abcdefghijkl", tok.Prefix)
	require.Equal(t, ids.HashToken("hub_pat_secret1"), tok.TokenHash)
	require.False(t, tok.Ephemeral)
	require.Equal(t, authStart, tok.CreatedAt)
	require.NotNil(t, tok.ExpiresAt)
	require.Equal(t, authStart.Add(90*24*time.Hour), *tok.ExpiresAt)
	require.Nil(t, tok.LastUsedAt)

	byHash, err := s.GetAPITokenByHash(ctx, ids.HashToken("hub_pat_secret1"))
	require.NoError(t, err)
	require.Equal(t, tok, byHash)

	_, err = s.GetAPITokenByHash(ctx, ids.HashToken("hub_pat_wrong"))
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.GetAPITokenByHash(ctx, "hub_pat_secret1")
	require.ErrorIs(t, err, ErrNotFound, "lookup is by hash only, never by the secret")
	_, err = s.GetAPIToken(ctx, "t-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)

	// No expiry.
	forever, err := s.CreateAPIToken(ctx, newTestToken(u.ID, "forever", "hub_pat_secret2", 0))
	require.NoError(t, err)
	require.Nil(t, forever.ExpiresAt)

	_, err = s.CreateAPIToken(ctx, newTestToken(u.ID, "neg", "hub_pat_secret3", -time.Hour))
	require.ErrorContains(t, err, "negative TTL")
	_, err = s.CreateAPIToken(ctx, newTestToken("u-zzzzzzzzzz", "orphan", "hub_pat_secret4", time.Hour))
	require.ErrorContains(t, err, "FOREIGN KEY")
}

func TestTokenUniqueConstraints(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	alice := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	bob := mustUser(t, s, api.ProviderLocal, "bob", api.RoleViewer)
	_, err := s.CreateAPIToken(ctx, newTestToken(alice.ID, "cli", "hub_pat_a", time.Hour))
	require.NoError(t, err)

	_, err = s.CreateAPIToken(ctx, newTestToken(alice.ID, "cli", "hub_pat_b", time.Hour))
	require.ErrorIs(t, err, ErrConflict, "name is unique per user")
	_, err = s.CreateAPIToken(ctx, newTestToken(bob.ID, "cli", "hub_pat_c", time.Hour))
	require.NoError(t, err, "the same name for another user is fine")
	_, err = s.CreateAPIToken(ctx, newTestToken(bob.ID, "other", "hub_pat_a", time.Hour))
	require.ErrorIs(t, err, ErrConflict, "token_hash is unique")
}

func TestTokenExpiry(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	short, err := s.CreateAPIToken(ctx, newTestToken(u.ID, "web-shell-abc", "hub_pat_short", time.Hour))
	require.NoError(t, err)
	_, err = s.CreateAPIToken(ctx, newTestToken(u.ID, "forever", "hub_pat_forever", 0))
	require.NoError(t, err)

	clock.Advance(time.Hour - time.Second)
	_, err = s.GetAPITokenByHash(ctx, short.TokenHash)
	require.NoError(t, err)

	clock.Advance(time.Second)
	_, err = s.GetAPITokenByHash(ctx, short.TokenHash)
	require.ErrorIs(t, err, ErrNotFound, "expired at expires_at")
	got, err := s.GetAPIToken(ctx, short.ID)
	require.NoError(t, err, "GetAPIToken still finds it, so the owner can see and revoke it")
	require.Equal(t, short.ID, got.ID)

	clock.Advance(10 * 365 * 24 * time.Hour)
	_, err = s.GetAPITokenByHash(ctx, ids.HashToken("hub_pat_forever"))
	require.NoError(t, err, "a token without expiry never expires")
}

func TestListTokens(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	alice := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	bob := mustUser(t, s, api.ProviderLocal, "bob", api.RoleAdmin)

	create := func(in NewAPIToken) {
		clock.Advance(time.Second)
		_, err := s.CreateAPIToken(ctx, in)
		require.NoError(t, err)
	}
	create(newTestToken(alice.ID, "a1", "hub_pat_a1", time.Hour))
	create(newTestToken(alice.ID, "a2", "hub_pat_a2", time.Hour))
	create(newTestToken(bob.ID, "b1", "hub_pat_b1", time.Hour))
	shell := newTestToken(bob.ID, "web-shell-xyz", "hub_pat_shell", time.Hour)
	shell.Ephemeral = true
	create(shell)

	names := func(ts []APIToken) []string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = t.Name
		}
		return out
	}
	own, err := s.ListAPITokens(ctx, alice.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"a2", "a1"}, names(own), "newest first")

	bobs, err := s.ListAPITokens(ctx, bob.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"b1"}, names(bobs), "ephemeral tokens are hidden")

	all, err := s.ListAPITokens(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"b1", "a2", "a1"}, names(all))
	require.Equal(t, bob.ID, all[0].UserID)

	_, err = s.GetAPITokenByHash(ctx, ids.HashToken("hub_pat_shell"))
	require.NoError(t, err, "hidden from listings, but the ephemeral token still authenticates")

	// Expired tokens are still listed (until revoked).
	clock.Advance(2 * time.Hour)
	own, err = s.ListAPITokens(ctx, alice.ID)
	require.NoError(t, err)
	require.Len(t, own, 2)

	none, err := s.ListAPITokens(ctx, "u-zzzzzzzzzz")
	require.NoError(t, err)
	require.NotNil(t, none)
	require.Empty(t, none)
}

func TestTouchAndDeleteToken(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)
	tok, err := s.CreateAPIToken(ctx, newTestToken(u.ID, "cli", "hub_pat_x", 0))
	require.NoError(t, err)

	wrote, err := s.TouchAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.True(t, wrote, "first use always writes")
	clock.Advance(TouchInterval - time.Second)
	wrote, err = s.TouchAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.False(t, wrote, "at most once per TouchInterval")
	clock.Advance(time.Second)
	wrote, err = s.TouchAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.True(t, wrote)

	got, err := s.GetAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.NotNil(t, got.LastUsedAt)
	require.Equal(t, authStart.Add(TouchInterval), *got.LastUsedAt)

	require.NoError(t, s.DeleteAPIToken(ctx, tok.ID))
	require.ErrorIs(t, s.DeleteAPIToken(ctx, tok.ID), ErrNotFound)
	_, err = s.GetAPITokenByHash(ctx, tok.TokenHash)
	require.ErrorIs(t, err, ErrNotFound, "revoked tokens stop working")
	wrote, err = s.TouchAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.False(t, wrote)
}

// CountActiveAPITokens counts one user's non-ephemeral, unexpired tokens.
func TestCountActiveAPITokens(t *testing.T) {
	s, clock := openManual(t)
	ctx := context.Background()
	alice := mustUser(t, s, api.ProviderLocal, "alice", api.RoleViewer)
	bob := mustUser(t, s, api.ProviderLocal, "bob", api.RoleViewer)
	count := func(userID string) int {
		t.Helper()
		n, err := s.CountActiveAPITokens(ctx, userID)
		require.NoError(t, err)
		return n
	}
	require.Zero(t, count(alice.ID))

	for _, in := range []NewAPIToken{
		newTestToken(alice.ID, "short", "hub_pat_short", time.Hour),
		newTestToken(alice.ID, "long", "hub_pat_long", 24*time.Hour),
		newTestToken(alice.ID, "forever", "hub_pat_forever", 0),
		newTestToken(bob.ID, "bob", "hub_pat_bob", time.Hour),
	} {
		_, err := s.CreateAPIToken(ctx, in)
		require.NoError(t, err)
	}
	shell := newTestToken(alice.ID, "web-shell-x", "hub_pat_shell", time.Hour)
	shell.Ephemeral = true
	_, err := s.CreateAPIToken(ctx, shell)
	require.NoError(t, err)

	require.Equal(t, 3, count(alice.ID), "the ephemeral token doesn't count")
	require.Equal(t, 1, count(bob.ID))
	clock.Advance(time.Hour)
	require.Equal(t, 2, count(alice.ID), "an expired token doesn't count")
	clock.Advance(24 * time.Hour)
	require.Equal(t, 1, count(alice.ID), "a token without expiry always counts")
	require.Zero(t, count("u-zzzzzzzzzz"))
}
