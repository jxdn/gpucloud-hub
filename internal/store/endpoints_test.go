package store

import (
	"context"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func newEndpoint(id, clusterID, name string) NewEndpoint {
	return NewEndpoint{ID: id, ClusterID: clusterID, Name: name, Runtime: "mock", Model: "m", GPUs: 0, Replicas: 1}
}

func revision(t *testing.T, s *Store, clusterID string) int64 {
	t.Helper()
	rev, err := s.DesiredRevision(context.Background(), clusterID)
	require.NoError(t, err)
	return rev
}

func connected(t *testing.T, s *Store, name string) Cluster {
	t.Helper()
	c := mustCluster(t, s, name)
	require.NoError(t, s.SetClusterStatus(context.Background(), c.ID, api.ClusterConnected))
	return c
}

func TestEndpointCreateBumpsRevisionAndRoundTrips(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	f.notes.Take()

	in := NewEndpoint{
		ID: "ep-aaaaaaaaaa", ClusterID: c.ID, Name: "qwen", Runtime: "vllm", Model: "Qwen/Qwen2.5-1.5B-Instruct",
		GPUs: 2, Replicas: 3, CPU: "4", Memory: "16Gi",
		ExtraArgs: []string{"--max-model-len", "8192"},
		Env:       map[string]string{"HF_HUB_OFFLINE": "1"},
	}
	e, err := f.s.CreateEndpoint(ctx, in)
	require.NoError(t, err)
	require.EqualValues(t, 2, revision(t, f.s, c.ID))
	require.Equal(t, []string{c.ID}, f.notes.Take())

	require.Equal(t, "edge-1", e.ClusterName)
	require.Equal(t, api.PhasePending, e.Phase)
	require.Equal(t, MsgWaitingForAgent, e.Message, "connected cluster")
	require.False(t, e.Deleting)
	require.Equal(t, in.ExtraArgs, e.ExtraArgs)
	require.Equal(t, in.Env, e.Env)
	require.Equal(t, 2, e.GPUs)
	require.Equal(t, 3, e.Replicas)
	require.Equal(t, "4", e.CPU)
	require.Equal(t, "16Gi", e.Memory)
	require.Equal(t, e.CreatedAt, e.UpdatedAt)
	require.Empty(t, e.URL, "the server fills the URL")

	got, err := f.s.GetEndpoint(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, e, got)
}

func TestEndpointEmptyArgsAndEnvStoredAsEmptyJSON(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1")
	e, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)
	require.Nil(t, e.ExtraArgs)
	require.Nil(t, e.Env)

	var args, env string
	require.NoError(t, f.s.sqlDB.QueryRowContext(ctx,
		`SELECT extra_args_json, env_json FROM endpoints WHERE id = ?`, e.ID).Scan(&args, &env))
	require.Equal(t, "[]", args)
	require.Equal(t, "{}", env)
}

func TestEndpointOnDisconnectedClusterGetsWaitingMessage(t *testing.T) {
	f := newFixture(t)
	c := mustCluster(t, f.s, "edge-1") // Pending
	e, err := f.s.CreateEndpoint(context.Background(), newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)
	require.Equal(t, MsgClusterNotConnected, e.Message)
}

func TestEndpointCreateErrorsDoNotBumpRevision(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)
	f.notes.Take()

	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "a"))
	require.ErrorIs(t, err, ErrConflict)
	require.EqualValues(t, 2, revision(t, f.s, c.ID), "failed create rolls back the bump")
	require.Empty(t, f.notes.Take())

	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-cccccccccc", "c-zzzzzzzzzz", "a"))
	require.ErrorIs(t, err, ErrNotFound)

	// Same name in another cluster is fine.
	other := connected(t, f.s, "edge-2")
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-dddddddddd", other.ID, "a"))
	require.NoError(t, err)
}

func TestMarkDeletingBumpsRevisionAndIsIdempotent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	created, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)
	f.notes.Take()

	e, hard, err := f.s.MarkEndpointDeleting(ctx, created.ID)
	require.NoError(t, err)
	require.False(t, hard, "connected cluster: wait for the agent to prune")
	require.True(t, e.Deleting)
	require.Equal(t, api.PhaseDeleting, e.Phase)
	require.True(t, e.UpdatedAt.After(created.UpdatedAt))
	require.EqualValues(t, 3, revision(t, f.s, c.ID))
	require.Equal(t, []string{c.ID}, f.notes.Take())

	stored, err := f.s.GetEndpoint(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, e, stored, "returned endpoint matches the row")

	// Again: no change, no bump, no notification.
	again, hard, err := f.s.MarkEndpointDeleting(ctx, created.ID)
	require.NoError(t, err)
	require.False(t, hard)
	require.Equal(t, e, again)
	require.EqualValues(t, 3, revision(t, f.s, c.ID))
	require.Empty(t, f.notes.Take())

	_, _, err = f.s.MarkEndpointDeleting(ctx, "ep-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestMarkDeletingOnNeverConnectedClusterHardDeletes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1") // Pending: never connected
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)

	e, hard, err := f.s.MarkEndpointDeleting(ctx, "ep-aaaaaaaaaa")
	require.NoError(t, err)
	require.True(t, hard)
	require.Equal(t, api.PhaseDeleting, e.Phase)
	_, err = f.s.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.ErrorIs(t, err, ErrNotFound)
	require.EqualValues(t, 3, revision(t, f.s, c.ID))
}

func TestNameStaysTakenWhileDeleting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	other := connected(t, f.s, "edge-2")
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "qwen"))
	require.NoError(t, err)

	// Only one live endpoint per name.
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "qwen"))
	require.ErrorIs(t, err, ErrConflict)
	require.NotErrorIs(t, err, ErrStillDeleting)

	// While the old one is being pruned, the name is still taken: both would
	// render the same Deployment with a different (immutable) selector.
	_, _, err = f.s.MarkEndpointDeleting(ctx, "ep-aaaaaaaaaa")
	require.NoError(t, err)
	rev := revision(t, f.s, c.ID)
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "qwen"))
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorIs(t, err, ErrStillDeleting)
	require.Equal(t, rev, revision(t, f.s, c.ID), "a refused create doesn't bump the revision")

	// Other clusters are not affected.
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-cccccccccc", other.ID, "qwen"))
	require.NoError(t, err)

	list, err := f.s.ListEndpoints(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, list, 1, "list includes the deleting endpoint")
	require.True(t, list[0].Deleting)

	// Once the agent has pruned it and the row is gone, the name is free.
	require.NoError(t, f.s.HardDeleteEndpoint(ctx, "ep-aaaaaaaaaa"))
	_, err = f.s.CreateEndpoint(ctx, newEndpoint("ep-bbbbbbbbbb", c.ID, "qwen"))
	require.NoError(t, err)
}

// The partial unique index still refuses two live rows with one name, even
// if a write ever bypassed CreateEndpoint's check.
func TestUniqueIndexIgnoresDeletingRows(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "qwen"))
	require.NoError(t, err)
	_, _, err = f.s.MarkEndpointDeleting(ctx, "ep-aaaaaaaaaa")
	require.NoError(t, err)

	insert := func(id string) error {
		_, err := f.s.sqlDB.ExecContext(ctx, `INSERT INTO endpoints (id, cluster_id, name, runtime, model, gpus, replicas, created_at, updated_at)
			VALUES (?, ?, 'qwen', 'mock', 'm', 0, 1, 'x', 'x')`, id, c.ID)
		return err
	}
	require.NoError(t, insert("ep-bbbbbbbbbb"), "a deleting row doesn't hold the index")
	err = insert("ep-cccccccccc")
	require.Error(t, err)
	require.True(t, isUniqueViolation(err))
}

func TestHardDeleteOnlyRemovesDeletingRows(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	_, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)

	require.ErrorIs(t, f.s.HardDeleteEndpoint(ctx, "ep-aaaaaaaaaa"), ErrNotFound, "live endpoint is protected")
	_, err = f.s.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.NoError(t, err)

	_, _, err = f.s.MarkEndpointDeleting(ctx, "ep-aaaaaaaaaa")
	require.NoError(t, err)
	revBefore := revision(t, f.s, c.ID)
	require.NoError(t, f.s.HardDeleteEndpoint(ctx, "ep-aaaaaaaaaa"))
	_, err = f.s.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, revBefore, revision(t, f.s, c.ID), "finishing a delete doesn't change desired state")
}

func TestListEndpointsAcrossClusters(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	b := mustCluster(t, f.s, "edge-2")
	a := mustCluster(t, f.s, "edge-1")
	for _, e := range []NewEndpoint{
		newEndpoint("ep-aaaaaaaaaa", b.ID, "zeta"),
		newEndpoint("ep-bbbbbbbbbb", a.ID, "beta"),
		newEndpoint("ep-cccccccccc", a.ID, "alpha"),
	} {
		_, err := f.s.CreateEndpoint(ctx, e)
		require.NoError(t, err)
	}
	all, err := f.s.ListEndpoints(ctx, "")
	require.NoError(t, err)
	var got []string
	for _, e := range all {
		got = append(got, e.ClusterName+"/"+e.Name)
	}
	require.Equal(t, []string{"edge-1/alpha", "edge-1/beta", "edge-2/zeta"}, got)

	none, err := f.s.ListEndpoints(ctx, "c-zzzzzzzzzz")
	require.NoError(t, err)
	require.NotNil(t, none)
	require.Empty(t, none)
}

func TestUpdateEndpointStatus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	created, err := f.s.CreateEndpoint(ctx, newEndpoint("ep-aaaaaaaaaa", c.ID, "a"))
	require.NoError(t, err)

	st := EndpointStatusUpdate{Phase: api.PhaseDeploying, ReadyReplicas: 0, Message: "0/1 ready"}
	require.NoError(t, f.s.UpdateEndpointStatus(ctx, created.ID, st))
	e1, err := f.s.GetEndpoint(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, api.PhaseDeploying, e1.Phase)
	require.Equal(t, "0/1 ready", e1.Message)
	require.True(t, e1.UpdatedAt.After(created.UpdatedAt))

	// Same report again (every 15 s): updated_at must not move.
	require.NoError(t, f.s.UpdateEndpointStatus(ctx, created.ID, st))
	e2, err := f.s.GetEndpoint(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, e1.UpdatedAt, e2.UpdatedAt)

	require.NoError(t, f.s.UpdateEndpointStatus(ctx, created.ID,
		EndpointStatusUpdate{Phase: api.PhaseReady, ReadyReplicas: 1}))
	e3, err := f.s.GetEndpoint(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, api.PhaseReady, e3.Phase)
	require.Equal(t, 1, e3.ReadyReplicas)
	require.Empty(t, e3.Message)
	require.True(t, e3.UpdatedAt.After(e2.UpdatedAt))

	// Deleting endpoints keep phase Deleting.
	_, _, err = f.s.MarkEndpointDeleting(ctx, created.ID)
	require.NoError(t, err)
	require.NoError(t, f.s.UpdateEndpointStatus(ctx, created.ID, EndpointStatusUpdate{Phase: api.PhaseReady, ReadyReplicas: 1}))
	e4, err := f.s.GetEndpoint(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, api.PhaseDeleting, e4.Phase)

	require.ErrorIs(t, f.s.UpdateEndpointStatus(ctx, "ep-zzzzzzzzzz", st), ErrNotFound)
}
