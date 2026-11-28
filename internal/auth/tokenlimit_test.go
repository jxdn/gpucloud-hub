package auth

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// TestTokenLimit: at most MaxActiveTokensPerUser active tokens per user
// (doc 10 §7). Ephemeral and expired tokens don't count; revoking frees a slot.
func TestTokenLimit(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	alice := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	bob := e.addUser(t, "bob", testPassword(), api.RoleViewer)
	create := func(userID, name, expiresIn string) (store.APIToken, error) {
		tok, _, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: userID, Name: name, ExpiresIn: expiresIn})
		return tok, err
	}

	// Two short-lived tokens, the rest long-lived, up to the cap.
	for i := range MaxActiveTokensPerUser {
		ttl := "720h"
		if i < 2 {
			ttl = "1h"
		}
		_, err := create(alice.ID, fmt.Sprintf("t%02d", i), ttl)
		require.NoError(t, err, "token %d", i)
	}
	before := len(e.events(t))

	_, err := create(alice.ID, "one-too-many", "720h")
	require.ErrorIs(t, err, ErrTokenLimit)
	require.Contains(t, err.Error(), "revoke an old token first")
	require.Len(t, e.events(t), before, "a refused token records no event")

	// Ephemeral web-shell tokens are neither counted nor capped.
	_, _, err = e.svc.CreateShellToken(ctx, alice.ID, ShellTokenTTL)
	require.NoError(t, err)

	// Other users have their own allowance.
	_, err = create(bob.ID, "cli", "")
	require.NoError(t, err)

	// Expired tokens don't count: the two 1h tokens lapse, freeing two slots.
	e.clock.Advance(time.Hour)
	_, err = create(alice.ID, "after-expiry-1", "720h")
	require.NoError(t, err)
	_, err = create(alice.ID, "after-expiry-2", "720h")
	require.NoError(t, err)
	_, err = create(alice.ID, "after-expiry-3", "720h")
	require.ErrorIs(t, err, ErrTokenLimit)

	// Revoking a token frees a slot.
	toks, err := e.st.ListAPITokens(ctx, alice.ID)
	require.NoError(t, err)
	require.NoError(t, e.svc.RevokeAPIToken(ctx, toks[0].ID, "local:alice", ""))
	_, err = create(alice.ID, "after-revoke", "720h")
	require.NoError(t, err)

	n, err := e.st.CountActiveAPITokens(ctx, alice.ID)
	require.NoError(t, err)
	require.Equal(t, MaxActiveTokensPerUser, n)
}
