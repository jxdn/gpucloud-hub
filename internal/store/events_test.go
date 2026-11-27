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

func TestEventActorAndIP(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	add := func(e api.Event) api.Event {
		got, err := f.s.AddEvent(ctx, e)
		require.NoError(t, err)
		return got
	}
	login := add(api.Event{Type: EventAuthLoginSucceeded, Message: "admin signed in",
		Actor: UserActor(api.ProviderLocal, "admin"), IP: "192.0.2.7"})
	add(api.Event{Type: EventAuthLoginFailed, Message: "login failed for local:mallory", IP: "198.51.100.9"})
	add(api.Event{ClusterID: "c-aaaaaaaaaa", Type: EventClusterConnected, Message: "x", Actor: AgentActor("c-aaaaaaaaaa")})
	add(api.Event{ClusterID: "c-aaaaaaaaaa", Type: EventClusterCreated, Message: "x", Actor: "local:admin", IP: "192.0.2.7"})
	add(api.Event{Type: EventAuthBootstrapAdmin, Message: "x", Actor: ActorSystem})

	all, err := f.s.ListEvents(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, all, 5)
	require.Equal(t, login, all[4], "actor and ip round-trip")
	require.Empty(t, all[3].Actor, "unknown actor stays empty")
	require.Equal(t, "agent:c-aaaaaaaaaa", all[2].Actor)

	byActor, err := f.s.ListEvents(ctx, EventFilter{Actor: "local:admin"})
	require.NoError(t, err)
	require.Len(t, byActor, 2)

	byType, err := f.s.ListEvents(ctx, EventFilter{Type: EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, byType, 1)
	require.Equal(t, "198.51.100.9", byType[0].IP)

	both, err := f.s.ListEvents(ctx, EventFilter{ClusterID: "c-aaaaaaaaaa", Actor: "local:admin", Type: EventClusterCreated})
	require.NoError(t, err)
	require.Len(t, both, 1)
}

// TypePrefixes is an allowlist applied in the query, so the limit counts
// only what is returned.
func TestEventsTypePrefixes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, typ := range []string{EventClusterCreated, EventAuthLoginFailed, EventShellOpened, EventEndpointCreated,
		EventK8sRequest, "clusterx.thing", "cluster", EventClusterDeleted} {
		_, err := f.s.AddEvent(ctx, api.Event{Type: typ, Message: typ})
		require.NoError(t, err)
	}
	allow := []string{"cluster.", "endpoint."}
	evs, err := f.s.ListEvents(ctx, EventFilter{TypePrefixes: allow})
	require.NoError(t, err)
	var types []string
	for _, e := range evs {
		types = append(types, e.Type)
	}
	require.Equal(t, []string{EventClusterDeleted, EventEndpointCreated, EventClusterCreated}, types)

	evs, err = f.s.ListEvents(ctx, EventFilter{TypePrefixes: allow, Limit: 2})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, EventEndpointCreated, evs[1].Type, "hidden events don't use up the limit")
	evs, err = f.s.ListEvents(ctx, EventFilter{TypePrefixes: allow, Type: EventShellOpened})
	require.NoError(t, err)
	require.Empty(t, evs)
	evs, err = f.s.ListEvents(ctx, EventFilter{TypePrefixes: []string{"shell."}})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	evs, err = f.s.ListEvents(ctx, EventFilter{})
	require.NoError(t, err)
	require.Len(t, evs, 8)
}
