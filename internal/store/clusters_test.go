package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

var nextClusterID = map[string]string{
	"edge-1": "c-aaaaaaaaaa", "edge-2": "c-bbbbbbbbbb", "lab": "c-cccccccccc",
}

func mustCluster(t *testing.T, s *Store, name string) Cluster {
	t.Helper()
	c, err := s.CreateCluster(context.Background(), NewCluster{ID: nextClusterID[name], Name: name, TokenHash: "hash-" + name})
	require.NoError(t, err)
	return c
}

func TestClusterCreateGetList(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	c := mustCluster(t, f.s, "lab")
	require.Equal(t, "c-cccccccccc", c.ID)
	require.Equal(t, "lab", c.Name)
	require.Equal(t, "hash-lab", c.TokenHash)
	require.Equal(t, api.ClusterPending, c.Status)
	require.EqualValues(t, 1, c.DesiredRevision)
	require.EqualValues(t, 0, c.AppliedRevision)
	require.Nil(t, c.LastSeenAt)
	require.Equal(t, time.UTC, c.CreatedAt.Location())
	require.WithinDuration(t, time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC), c.CreatedAt, 10*time.Second, "uses the store's clock")

	byID, err := f.s.GetCluster(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, c, byID)
	byName, err := f.s.GetClusterByName(ctx, "lab")
	require.NoError(t, err)
	require.Equal(t, c, byName)

	mustCluster(t, f.s, "edge-2")
	mustCluster(t, f.s, "edge-1")
	list, err := f.s.ListClusters(ctx)
	require.NoError(t, err)
	names := []string{}
	for _, c := range list {
		names = append(names, c.Name)
	}
	require.Equal(t, []string{"edge-1", "edge-2", "lab"}, names, "sorted by name")
}

func TestClusterEmptyListIsNotNil(t *testing.T) {
	f := newFixture(t)
	list, err := f.s.ListClusters(context.Background())
	require.NoError(t, err)
	require.NotNil(t, list, "empty list must encode as [] not null")
	require.Empty(t, list)
}

func TestClusterDuplicateName(t *testing.T) {
	f := newFixture(t)
	mustCluster(t, f.s, "edge-1")
	_, err := f.s.CreateCluster(context.Background(), NewCluster{ID: "c-dddddddddd", Name: "edge-1", TokenHash: "x"})
	require.ErrorIs(t, err, ErrConflict)
}

func TestClusterNotFound(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.s.GetCluster(ctx, "c-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.s.GetClusterByName(ctx, "nope")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, f.s.DeleteCluster(ctx, "c-zzzzzzzzzz"), ErrNotFound)
	require.ErrorIs(t, f.s.SetClusterStatus(ctx, "c-zzzzzzzzzz", api.ClusterConnected), ErrNotFound)
	require.ErrorIs(t, f.s.UpdateClusterFacts(ctx, "c-zzzzzzzzzz", ClusterFacts{}), ErrNotFound)
	_, err = f.s.DesiredRevision(ctx, "c-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestClusterStatusAndFacts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1")

	require.NoError(t, f.s.SetClusterStatus(ctx, c.ID, api.ClusterConnected))
	require.NoError(t, f.s.UpdateClusterFacts(ctx, c.ID, ClusterFacts{
		AgentVersion: "v0.1.0", KubernetesVersion: "v1.35.0", NodeCount: 3, GPUAllocatable: 8,
		AppliedRevision: 1, ApplyError: "boom",
	}))
	got, err := f.s.GetCluster(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, api.ClusterConnected, got.Status)
	require.Equal(t, "v0.1.0", got.AgentVersion)
	require.Equal(t, "v1.35.0", got.KubernetesVersion)
	require.Equal(t, 3, got.NodeCount)
	require.Equal(t, 8, got.GPUAllocatable)
	require.EqualValues(t, 1, got.AppliedRevision)
	require.Equal(t, "boom", got.ApplyError)
	require.NotNil(t, got.LastSeenAt)
	require.True(t, got.LastSeenAt.After(got.CreatedAt))

	require.NoError(t, f.s.SetClusterStatus(ctx, c.ID, api.ClusterDisconnected))
	got, err = f.s.GetCluster(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, api.ClusterDisconnected, got.Status)
}

func TestClusterDeleteCascadesToEndpointsButKeepsEvents(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1")
	other := mustCluster(t, f.s, "edge-2")
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "b"))
	require.NoError(t, err)
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-cccccccccc", other.ID, "a"))
	require.NoError(t, err)
	_, err = f.s.AddEvent(ctx, api.Event{ClusterID: c.ID, Type: EventClusterCreated, Message: "created"})
	require.NoError(t, err)

	require.NoError(t, f.s.DeleteCluster(ctx, c.ID))

	_, err = f.s.GetCluster(ctx, c.ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.s.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.ErrorIs(t, err, ErrNotFound)
	all, err := f.s.ListEndpoints(ctx, "")
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "ep-cccccccccc", all[0].ID, "other clusters' endpoints are untouched")

	events, err := f.s.ListEvents(ctx, EventFilter{ClusterID: c.ID})
	require.NoError(t, err)
	require.Len(t, events, 1, "events outlive their cluster")

	// The name is free again.
	_, err = f.s.CreateCluster(ctx, NewCluster{ID: "c-dddddddddd", Name: "edge-1", TokenHash: "x"})
	require.NoError(t, err)
}

func TestDisconnectAll(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b, c := mustCluster(t, f.s, "edge-1"), mustCluster(t, f.s, "edge-2"), mustCluster(t, f.s, "edge-3")
	require.NoError(t, f.s.SetClusterStatus(ctx, a.ID, api.ClusterConnected))
	require.NoError(t, f.s.SetClusterStatus(ctx, b.ID, api.ClusterConnected))

	n, err := f.s.DisconnectAll(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	for id, want := range map[string]api.ClusterStatus{a.ID: api.ClusterDisconnected, b.ID: api.ClusterDisconnected, c.ID: api.ClusterPending} {
		got, err := f.s.GetCluster(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, got.Status, id)
	}
	n, err = f.s.DisconnectAll(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

// SetVersionSkew reports a change only when the stored skew differs (doc 11 §5).
func TestSetVersionSkew(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := mustCluster(t, f.s, "edge-1"), mustCluster(t, f.s, "edge-2")

	changed, err := f.s.SetVersionSkew(ctx, a.ID, "")
	require.NoError(t, err)
	require.False(t, changed, "new clusters start with no skew")

	changed, err = f.s.SetVersionSkew(ctx, a.ID, "agent v0.5.0, hub v0.6.0")
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = f.s.SetVersionSkew(ctx, a.ID, "agent v0.5.0, hub v0.6.0")
	require.NoError(t, err)
	require.False(t, changed)

	changed, err = f.s.SetVersionSkew(ctx, b.ID, "")
	require.NoError(t, err)
	require.False(t, changed, "each cluster has its own skew")

	changed, err = f.s.SetVersionSkew(ctx, a.ID, "")
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = f.s.SetVersionSkew(ctx, "c-zzzzzzzzzz", "x")
	require.NoError(t, err)
	require.False(t, changed, "an unknown cluster is no change")
}
