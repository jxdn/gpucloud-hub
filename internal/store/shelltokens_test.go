package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func TestDeleteEphemeralAPITokens(t *testing.T) {
	s, _ := openManual(t)
	ctx := context.Background()
	u := mustUser(t, s, api.ProviderLocal, "admin", api.RoleAdmin)

	keep, err := s.CreateAPIToken(ctx, newTestToken(u.ID, "hubctl", "hub_pat_keep", time.Hour))
	require.NoError(t, err)
	for _, name := range []string{"web-shell-a", "web-shell-b"} {
		in := newTestToken(u.ID, name, "hub_pat_"+name, time.Hour)
		in.Ephemeral = true
		_, err := s.CreateAPIToken(ctx, in)
		require.NoError(t, err)
	}

	n, err := s.DeleteEphemeralAPITokens(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	_, err = s.GetAPIToken(ctx, keep.ID)
	require.NoError(t, err, "normal tokens survive")

	n, err = s.DeleteEphemeralAPITokens(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}
