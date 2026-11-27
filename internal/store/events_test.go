package store

import (
	"context"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func TestEventsAddAndList(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	add := func(clusterID, endpointID, typ string) api.Event {
		e, err := f.s.AddEvent(ctx, api.Event{ClusterID: clusterID, EndpointID: endpointID, Type: typ, Message: typ})
		require.NoError(t, err)
		return e
	}
	first := add("c-aaaaaaaaaa", "", EventClusterCreated)
	require.Positive(t, first.ID)
	require.False(t, first.CreatedAt.IsZero())
	add("c-aaaaaaaaaa", "ep-aaaaaaaaaa", EventEndpointCreated)
	add("c-bbbbbbbbbb", "", EventClusterCreated)
	add("", "", EventShellOpened)
	last := add("c-aaaaaaaaaa", "ep-aaaaaaaaaa", EventEndpointPhaseChanged)

	all, err := f.s.ListEvents(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, all, 5)
	require.Equal(t, last, all[0], "newest first, and what AddEvent returns matches the row")
	require.Equal(t, first, all[4])
	require.Empty(t, all[1].ClusterID, "events without a cluster read back as empty")

	byCluster, err := f.s.ListEvents(ctx, EventFilter{ClusterID: "c-aaaaaaaaaa"})
	require.NoError(t, err)
	require.Len(t, byCluster, 3)

	byEndpoint, err := f.s.ListEvents(ctx, EventFilter{ClusterID: "c-aaaaaaaaaa", EndpointID: "ep-aaaaaaaaaa"})
	require.NoError(t, err)
	require.Len(t, byEndpoint, 2)

	limited, err := f.s.ListEvents(ctx, EventFilter{Limit: 2})
	require.NoError(t, err)
	require.Len(t, limited, 2)
	require.Equal(t, last.ID, limited[0].ID)

	none, err := f.s.ListEvents(ctx, EventFilter{ClusterID: "c-zzzzzzzzzz"})
	require.NoError(t, err)
	require.NotNil(t, none)
	require.Empty(t, none)
}

func TestEventLimitBounds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	require.NoError(t, f.s.InTx(ctx, func(tx *Tx) error {
		for range MaxEventLimit + 10 {
			if _, err := tx.AddEvent(ctx, api.Event{Type: EventShellOpened, Message: "x"}); err != nil {
				return err
			}
		}
		return nil
	}))
	for limit, want := range map[int]int{0: DefaultEventLimit, -5: DefaultEventLimit, 10: 10, 10_000: MaxEventLimit} {
		got, err := f.s.ListEvents(ctx, EventFilter{Limit: limit})
		require.NoError(t, err)
		require.Len(t, got, want, "limit %d", limit)
	}
}
