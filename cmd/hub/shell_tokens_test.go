package main

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// A web-shell token left by a hub that crashed is deleted at startup
// (doc 10 §9.4); normal tokens stay.
func TestStartupDeletesLeftoverShellTokens(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir)
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, store.NewUser{ID: ids.NewUserID(), ProviderID: api.ProviderLocal, Username: "admin", Role: api.RoleAdmin})
	require.NoError(t, err)
	shellTok := store.NewAPIToken{ID: ids.NewAPITokenID(), UserID: u.ID, Name: "web-shell-x", Prefix: "abcdefghijkl",
		TokenHash: ids.HashToken("shell"), Ephemeral: true, TTL: time.Hour}
	_, err = st.CreateAPIToken(ctx, shellTok)
	require.NoError(t, err)
	keep := store.NewAPIToken{ID: ids.NewAPITokenID(), UserID: u.ID, Name: "hubctl", Prefix: "abcdefghijkl",
		TokenHash: ids.HashToken("keep"), TTL: time.Hour}
	_, err = st.CreateAPIToken(ctx, keep)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	logs := startAndStop(t, map[string]string{"HUB_DATA_DIR": dir, "HUB_LISTEN_ADDR": "127.0.0.1:0"})
	require.Contains(t, logs, `"msg":"deleted web-shell tokens left by a previous run","tokens":1`)

	st, err = store.Open(ctx, dir)
	require.NoError(t, err)
	defer func() { _ = st.Close() }()
	_, err = st.GetAPIToken(ctx, shellTok.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = st.GetAPIToken(ctx, keep.ID)
	require.NoError(t, err)
}
