package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExternalEndpoints(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	e, err := f.s.CreateExternalEndpoint(ctx, ExternalEndpoint{ID: "ext-bbbbbbbbbb", Name: "lab-vllm",
		UpstreamURL: "http://10.1.2.3:8000/v1", Model: "llama", APIKey: "secret"})
	require.NoError(t, err)
	require.False(t, e.CreatedAt.IsZero())
	_, err = f.s.CreateExternalEndpoint(ctx, ExternalEndpoint{ID: "ext-aaaaaaaaaa", Name: "a-first",
		DisplayName: "First", UpstreamURL: "https://x.example/v1", Model: "m"})
	require.NoError(t, err)

	_, err = f.s.CreateExternalEndpoint(ctx, ExternalEndpoint{ID: "ext-cccccccccc", Name: "lab-vllm",
		UpstreamURL: "http://10.1.2.4/v1", Model: "m"})
	require.ErrorIs(t, err, ErrConflict)

	got, err := f.s.GetExternalEndpoint(ctx, "ext-bbbbbbbbbb")
	require.NoError(t, err)
	require.Equal(t, e, got)

	list, err := f.s.ListExternalEndpoints(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "a-first", list[0].Name)
	require.Equal(t, "First", list[0].DisplayName)

	require.NoError(t, f.s.DeleteExternalEndpoint(ctx, "ext-bbbbbbbbbb"))
	require.ErrorIs(t, f.s.DeleteExternalEndpoint(ctx, "ext-bbbbbbbbbb"), ErrNotFound)
	_, err = f.s.GetExternalEndpoint(ctx, "ext-bbbbbbbbbb")
	require.ErrorIs(t, err, ErrNotFound)
}
