package auth

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

func TestShellToken(t *testing.T) {
	clk := newClock()
	e := newEnv(t, cheapParams, store.WithClock(clk.Now))
	opts := testOptions()
	opts.TokenMaxTTL = 30 * time.Minute // the hub's token limits don't apply
	opts.TokenDefaultTTL = 10 * time.Minute
	svc, err := NewService(e.st, opts, e.local)
	require.NoError(t, err)
	ctx := context.Background()
	admin := e.addUser(t, "admin", "", api.RoleAdmin)

	tok, secret, err := svc.CreateShellToken(ctx, admin.ID, ShellTokenTTL)
	require.NoError(t, err)
	require.True(t, tok.Ephemeral)
	require.Equal(t, "web-shell-"+strings.TrimPrefix(tok.ID, ids.PrefixAPIToken), tok.Name)
	require.Equal(t, clk.Now().Add(time.Hour), *tok.ExpiresAt)
	require.True(t, looksLikeAPIToken(secret))
	require.Empty(t, e.events(t), "no auth.token_created: the shell records shell.opened")

	listed, err := e.st.ListAPITokens(ctx, admin.ID)
	require.NoError(t, err)
	require.Empty(t, listed, "hidden from the user's token list")

	req := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	p, err := svc.AuthenticateRequest(req)
	require.NoError(t, err)
	require.Equal(t, admin.ID, p.UserID)
	require.Equal(t, tok.ID, p.TokenID)

	clk.Advance(time.Hour)
	_, err = svc.AuthenticateRequest(req)
	require.ErrorIs(t, err, ErrUnauthenticated, "expires after an hour")

	require.NoError(t, svc.DeleteShellToken(ctx, tok.ID))
	require.NoError(t, svc.DeleteShellToken(ctx, tok.ID), "already gone is fine")
	_, err = e.st.GetAPIToken(ctx, tok.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, _, err = svc.CreateShellToken(ctx, admin.ID, 0)
	require.Error(t, err)
	_, _, err = svc.CreateShellToken(ctx, "u-zzzzzzzzzz", time.Hour)
	require.Error(t, err, "unknown user")
}
