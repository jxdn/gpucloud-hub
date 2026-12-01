package status

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

const testIP = "192.0.2.10"

// clock is a settable fake time.
type clock struct {
	mu    sync.Mutex
	now   time.Time
	onNow func() // if set, called on every read
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onNow != nil {
		c.onNow()
	}
	return c.now
}

func (c *clock) setOnNow(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onNow = fn
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	clock *clock
	dir   string // the store's data directory, for reopening it
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := &clock{now: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	f := &fixture{t: t, ctx: context.Background(), clock: clk, dir: t.TempDir()}
	f.reopen()
	t.Cleanup(func() { _ = f.st.Close() })
	return f
}

// reopen closes the store, if open, and opens it again: a hub restart.
func (f *fixture) reopen() {
	f.t.Helper()
	if f.st != nil {
		require.NoError(f.t, f.st.Close())
	}
	st, err := store.Open(f.ctx, f.dir, store.WithClock(f.clock.Now))
	require.NoError(f.t, err)
	f.st = st
}

// cluster creates a cluster in this status.
func (f *fixture) cluster(name string, status api.ClusterStatus) store.Cluster {
	f.t.Helper()
	c, err := f.st.CreateCluster(f.ctx, store.NewCluster{ID: ids.NewClusterID(), Name: name, TokenHash: ids.HashToken(ids.NewToken())})
	require.NoError(f.t, err)
	if status != api.ClusterPending {
		require.NoError(f.t, f.st.SetClusterStatus(f.ctx, c.ID, status))
	}
	return f.get(c.ID)
}

func (f *fixture) get(clusterID string) store.Cluster {
	f.t.Helper()
	c, err := f.st.GetCluster(f.ctx, clusterID)
	require.NoError(f.t, err)
	return c
}

func (f *fixture) endpoint(clusterID, name string) store.Endpoint {
	f.t.Helper()
	e, err := f.st.CreateEndpoint(f.ctx, store.NewEndpoint{
		ID: ids.NewEndpointID(), ClusterID: clusterID, Name: name, Runtime: api.RuntimeMock, Model: "mock", Replicas: 1,
	})
	require.NoError(f.t, err)
	return e
}

func (f *fixture) ep(id string) store.Endpoint {
	f.t.Helper()
	e, err := f.st.GetEndpoint(f.ctx, id)
	require.NoError(f.t, err)
	return e
}

func (f *fixture) markDeleting(id string) {
	f.t.Helper()
	_, hard, err := f.st.MarkEndpointDeleting(f.ctx, id)
	require.NoError(f.t, err)
	require.False(f.t, hard)
}

func (f *fixture) ingest(clusterID string, st api.AgentStatus) Result {
	f.t.Helper()
	require.NoError(f.t, st.Validate(), "tests send only reports the handler would accept")
	res, err := Ingest(f.ctx, f.st, Report{ClusterID: clusterID, IP: testIP, Status: st})
	require.NoError(f.t, err)
	return res
}

func (f *fixture) events(typ string) []api.Event {
	f.t.Helper()
	evs, err := f.st.ListEvents(f.ctx, store.EventFilter{Type: typ, Limit: store.MaxEventLimit})
	require.NoError(f.t, err)
	return evs
}

func epStatus(id string, phase api.EndpointPhase, ready int, msg string) api.EndpointStatus {
	return api.EndpointStatus{ID: id, Phase: phase, Replicas: 1, ReadyReplicas: ready, Message: msg}
}

func TestIngestClusterFacts(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	require.Nil(t, c.LastSeenAt)

	f.ingest(c.ID, api.AgentStatus{AgentVersion: "v0.5.0", KubernetesVersion: "v1.34.2", NodeCount: 3, GPUAllocatable: 8, AppliedRevision: 1})
	got := f.get(c.ID)
	require.Equal(t, "v0.5.0", got.AgentVersion)
	require.Equal(t, "v1.34.2", got.KubernetesVersion)
	require.Equal(t, 3, got.NodeCount)
	require.Equal(t, 8, got.GPUAllocatable)
	require.Equal(t, int64(1), got.AppliedRevision)
	require.Empty(t, got.ApplyError)
	require.NotNil(t, got.LastSeenAt)
	require.True(t, got.LastSeenAt.Equal(f.clock.Now()))
	require.Equal(t, api.ClusterConnected, got.Status, "the tunnel owns the status")

	f.clock.advance(15 * time.Second)
	f.ingest(c.ID, api.AgentStatus{AgentVersion: "v0.5.0", NodeCount: 2, AppliedRevision: 1})
	got = f.get(c.ID)
	require.Equal(t, 2, got.NodeCount)
	require.True(t, got.LastSeenAt.Equal(f.clock.Now()))

	// A Disconnected cluster stays Disconnected: only the tunnel connects it.
	d := f.cluster("edge-2", api.ClusterDisconnected)
	f.ingest(d.ID, api.AgentStatus{AppliedRevision: 1})
	require.Equal(t, api.ClusterDisconnected, f.get(d.ID).Status)
}

func TestIngestUnknownCluster(t *testing.T) {
	f := newFixture(t)
	_, err := Ingest(f.ctx, f.st, Report{ClusterID: ids.NewClusterID(), Status: api.AgentStatus{}})
	require.ErrorIs(t, err, store.ErrNotFound)
}

// T15 accept: apply_error events, deduplicated.
func TestIngestApplyErrorEvents(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	report := func(applyErr string) Result {
		return f.ingest(c.ID, api.AgentStatus{AppliedRevision: 1, ApplyError: applyErr})
	}

	require.False(t, report("").ApplyError)
	require.Empty(t, f.events(store.EventClusterApplyError))

	require.True(t, report("apply Deployment/inf-a: forbidden").ApplyError)
	evs := f.events(store.EventClusterApplyError)
	require.Len(t, evs, 1)
	require.Equal(t, "apply failed: apply Deployment/inf-a: forbidden", evs[0].Message)
	require.Equal(t, c.ID, evs[0].ClusterID)
	require.Empty(t, evs[0].EndpointID)
	require.Equal(t, store.AgentActor(c.ID), evs[0].Actor)
	require.Equal(t, testIP, evs[0].IP)
	require.Equal(t, "apply Deployment/inf-a: forbidden", f.get(c.ID).ApplyError)

	// The agent repeats the same failure every 15 s: no new events.
	for range 5 {
		f.clock.advance(15 * time.Second)
		require.False(t, report("apply Deployment/inf-a: forbidden").ApplyError)
	}
	require.Len(t, f.events(store.EventClusterApplyError), 1)

	// A different error is news.
	require.True(t, report("apply Service/inf-a: conflict").ApplyError)
	require.Len(t, f.events(store.EventClusterApplyError), 2)

	// Cleared: no event, the field empties.
	require.False(t, report("").ApplyError)
	require.Empty(t, f.get(c.ID).ApplyError)
	require.Len(t, f.events(store.EventClusterApplyError), 2)

	// Failing again after a success is a new occurrence.
	require.True(t, report("apply Service/inf-a: conflict").ApplyError)
	require.Len(t, f.events(store.EventClusterApplyError), 3)
}

func TestIngestApplyErrorIsCut(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	long := strings.Repeat("é", MaxApplyErrorBytes) // 2 bytes each
	f.ingest(c.ID, api.AgentStatus{ApplyError: long})
	got := f.get(c.ID).ApplyError
	require.Len(t, got, MaxApplyErrorBytes)
	evs := f.events(store.EventClusterApplyError)
	require.Len(t, evs, 1)
	require.Len(t, evs[0].Message, len("apply failed: ")+MaxEventApplyError)

	// The same long error again is the same (cut) error: deduplicated.
	f.ingest(c.ID, api.AgentStatus{ApplyError: long})
	require.Len(t, f.events(store.EventClusterApplyError), 1)
}

// T15 accept: phase-change events.
func TestIngestPhaseChanges(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	a := f.endpoint(c.ID, "alpha")
	b := f.endpoint(c.ID, "beta")
	rev := f.get(c.ID).DesiredRevision

	res := f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev, Endpoints: []api.EndpointStatus{
		epStatus(a.ID, api.PhaseDeploying, 0, "0/1 ready: pulling image"),
		epStatus(b.ID, api.PhaseDeploying, 0, "creating deployment"),
	}})
	require.Equal(t, 2, res.PhaseChanges)
	got := f.ep(a.ID)
	require.Equal(t, api.PhaseDeploying, got.Phase)
	require.Equal(t, "0/1 ready: pulling image", got.Message)
	require.Equal(t, 0, got.ReadyReplicas)
	evs := f.events(store.EventEndpointPhaseChanged)
	require.Len(t, evs, 2)
	require.Equal(t, "Pending → Deploying", evs[0].Message)
	require.Equal(t, c.ID, evs[0].ClusterID)
	require.Equal(t, store.AgentActor(c.ID), evs[0].Actor)
	require.Equal(t, testIP, evs[0].IP)
	require.ElementsMatch(t, []string{a.ID, b.ID}, []string{evs[0].EndpointID, evs[1].EndpointID})

	// Same phase, new message and ready count: stored, no event.
	f.clock.advance(15 * time.Second)
	res = f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev, Endpoints: []api.EndpointStatus{
		epStatus(a.ID, api.PhaseDeploying, 0, "0/1 ready: starting (startup probe)"),
		epStatus(b.ID, api.PhaseDeploying, 0, "creating deployment"),
	}})
	require.Zero(t, res.PhaseChanges)
	require.Equal(t, "0/1 ready: starting (startup probe)", f.ep(a.ID).Message)
	require.Len(t, f.events(store.EventEndpointPhaseChanged), 2)

	// Ready, and Failed with the reason in the event.
	f.clock.advance(15 * time.Second)
	res = f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev, Endpoints: []api.EndpointStatus{
		epStatus(a.ID, api.PhaseReady, 1, ""),
		epStatus(b.ID, api.PhaseFailed, 0, "ImagePullBackOff: Back-off pulling image"),
	}})
	require.Equal(t, 2, res.PhaseChanges)
	got = f.ep(a.ID)
	require.Equal(t, api.PhaseReady, got.Phase)
	require.Equal(t, 1, got.ReadyReplicas)
	require.Empty(t, got.Message)
	require.True(t, got.UpdatedAt.Equal(f.clock.Now()))
	require.Equal(t, api.PhaseFailed, f.ep(b.ID).Phase)

	byEP := map[string]string{}
	for _, e := range f.events(store.EventEndpointPhaseChanged)[:2] {
		byEP[e.EndpointID] = e.Message
	}
	require.Equal(t, map[string]string{
		a.ID: "Deploying → Ready",
		b.ID: "Deploying → Failed: ImagePullBackOff: Back-off pulling image",
	}, byEP)

	// Unchanged reports write nothing.
	before := len(f.events(""))
	f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev, Endpoints: []api.EndpointStatus{
		epStatus(a.ID, api.PhaseReady, 1, ""),
		epStatus(b.ID, api.PhaseFailed, 0, "ImagePullBackOff: Back-off pulling image"),
	}})
	require.Len(t, f.events(""), before)
}

func TestIngestFailedMessageInEventIsCut(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	a := f.endpoint(c.ID, "alpha")
	msg := "Unschedulable: " + strings.Repeat("x", 1000)
	f.ingest(c.ID, api.AgentStatus{Endpoints: []api.EndpointStatus{epStatus(a.ID, api.PhaseFailed, 0, msg)}})
	require.Equal(t, msg, f.ep(a.ID).Message, "the endpoint keeps the whole message")
	evs := f.events(store.EventEndpointPhaseChanged)
	require.Len(t, evs, 1)
	require.Equal(t, "Pending → Failed: "+msg[:MaxEventEndpointMsg], evs[0].Message)
}

// Reports only change live endpoints of the reporting cluster.
func TestIngestIgnoresForeignAndDeletingEndpoints(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	other := f.cluster("edge-2", api.ClusterConnected)
	theirs := f.endpoint(other.ID, "theirs")
	gone := f.endpoint(c.ID, "gone")
	f.markDeleting(gone.ID)

	res := f.ingest(c.ID, api.AgentStatus{
		AppliedRevision:    0, // behind: no deletion either
		PresentEndpointIDs: []string{gone.ID},
		Endpoints: []api.EndpointStatus{
			epStatus(theirs.ID, api.PhaseReady, 1, ""),
			epStatus(gone.ID, api.PhaseReady, 1, ""),
			epStatus(ids.NewEndpointID(), api.PhaseReady, 1, ""), // unknown
		},
	})
	require.Zero(t, res.PhaseChanges)
	require.Equal(t, api.PhasePending, f.ep(theirs.ID).Phase, "another cluster's agent can't change it")
	got := f.ep(gone.ID)
	require.Equal(t, api.PhaseDeleting, got.Phase, "deleting endpoints keep phase Deleting")
	require.True(t, got.Deleting)
	require.Empty(t, f.events(store.EventEndpointPhaseChanged))
}

// T15 accept: deletion completion, only when the endpoint is absent and the
// revision that removed it is applied.
func TestIngestDeletionCompletion(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	keep := f.endpoint(c.ID, "keep")
	del := f.endpoint(c.ID, "del")
	created := f.get(c.ID).DesiredRevision
	f.ingest(c.ID, api.AgentStatus{AppliedRevision: created, PresentEndpointIDs: []string{keep.ID, del.ID},
		Endpoints: []api.EndpointStatus{epStatus(keep.ID, api.PhaseReady, 1, ""), epStatus(del.ID, api.PhaseReady, 1, "")}})

	f.markDeleting(del.ID)
	removed := f.get(c.ID).DesiredRevision
	require.Equal(t, created+1, removed)

	tests := []struct {
		name    string
		applied int64
		present []string
	}{
		{"still present, revision not applied", created, []string{keep.ID, del.ID}},
		{"absent, revision not applied", created, []string{keep.ID}}, // e.g. never created, or the agent is behind
		{"revision applied, still present", removed, []string{keep.ID, del.ID}},
	}
	for _, tt := range tests {
		res := f.ingest(c.ID, api.AgentStatus{AppliedRevision: tt.applied, PresentEndpointIDs: tt.present,
			Endpoints: []api.EndpointStatus{epStatus(keep.ID, api.PhaseReady, 1, "")}})
		require.Empty(t, res.Deleted, tt.name)
		require.True(t, f.ep(del.ID).Deleting, tt.name)
	}
	require.Empty(t, f.events(store.EventEndpointDeleted))

	// Absent and applied: gone.
	res := f.ingest(c.ID, api.AgentStatus{AppliedRevision: removed, PresentEndpointIDs: []string{keep.ID},
		Endpoints: []api.EndpointStatus{epStatus(keep.ID, api.PhaseReady, 1, "")}})
	require.Equal(t, []string{del.ID}, res.Deleted)
	_, err := f.st.GetEndpoint(f.ctx, del.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, api.PhaseReady, f.ep(keep.ID).Phase, "live endpoints are never deleted")
	evs := f.events(store.EventEndpointDeleted)
	require.Len(t, evs, 1)
	require.Equal(t, del.ID, evs[0].EndpointID)
	require.Equal(t, c.ID, evs[0].ClusterID)
	require.Equal(t, `endpoint "del" deleted from the cluster`, evs[0].Message)
	require.Equal(t, store.AgentActor(c.ID), evs[0].Actor)

	// The name is free again.
	f.endpoint(c.ID, "del")

	// Once is enough: the next report deletes nothing more.
	res = f.ingest(c.ID, api.AgentStatus{AppliedRevision: removed, PresentEndpointIDs: []string{keep.ID}})
	require.Empty(t, res.Deleted)
	require.Len(t, f.events(store.EventEndpointDeleted), 1)
}

// A later change (another endpoint created) raises the desired revision past
// the one that removed the endpoint: the deletion waits for the agent to
// catch up with it too, since the hub compares with the current revision.
func TestIngestDeletionWaitsForCurrentRevision(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	del := f.endpoint(c.ID, "del")
	f.markDeleting(del.ID)
	removed := f.get(c.ID).DesiredRevision
	f.endpoint(c.ID, "later")
	current := f.get(c.ID).DesiredRevision
	require.Greater(t, current, removed)

	require.Empty(t, f.ingest(c.ID, api.AgentStatus{AppliedRevision: removed}).Deleted)
	require.Equal(t, []string{del.ID}, f.ingest(c.ID, api.AgentStatus{AppliedRevision: current}).Deleted)
}

// Deleting endpoints of other clusters are never finished by this agent.
func TestIngestDeletionOnlyInOwnCluster(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	other := f.cluster("edge-2", api.ClusterConnected)
	theirs := f.endpoint(other.ID, "theirs")
	f.markDeleting(theirs.ID)

	res := f.ingest(c.ID, api.AgentStatus{AppliedRevision: 1 << 40})
	require.Empty(t, res.Deleted)
	require.True(t, f.ep(theirs.ID).Deleting)
}

func TestIngestPendingEndpoints(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterDisconnected)
	a := f.endpoint(c.ID, "alpha")
	require.Equal(t, store.MsgClusterNotConnected, a.Message)
	rev := f.get(c.ID).DesiredRevision

	// The agent reports but hasn't applied the endpoint yet: it is reachable,
	// so "not connected" is wrong; the endpoint waits for the agent.
	res := f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev - 1})
	require.Zero(t, res.PhaseChanges)
	got := f.ep(a.ID)
	require.Equal(t, api.PhasePending, got.Phase)
	require.Equal(t, store.MsgWaitingForAgent, got.Message)

	// Applied but absent from endpoints (rare): stays Pending, same message,
	// nothing moves.
	updated := got.UpdatedAt
	f.clock.advance(time.Minute)
	f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev})
	got = f.ep(a.ID)
	require.Equal(t, api.PhasePending, got.Phase)
	require.Equal(t, store.MsgWaitingForAgent, got.Message)
	require.True(t, got.UpdatedAt.Equal(updated))
	require.Empty(t, f.events(store.EventEndpointPhaseChanged))

	// A Deploying endpoint the agent stops mentioning keeps its last status.
	f.ingest(c.ID, api.AgentStatus{AppliedRevision: rev, Endpoints: []api.EndpointStatus{epStatus(a.ID, api.PhaseDeploying, 0, "0/1 ready")}})
	f.ingest(c.ID, api.AgentStatus{AppliedRevision: 0}) // agent restarted
	got = f.ep(a.ID)
	require.Equal(t, api.PhaseDeploying, got.Phase)
	require.Equal(t, "0/1 ready", got.Message)
}

// Everything in one report commits together or not at all: a failure after
// the cluster facts were written (here the context ends when the store reads
// the clock the second time, for the apply_error event) leaves no trace.
func TestIngestIsOneTransaction(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	a := f.endpoint(c.ID, "alpha")

	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	reads := 0
	f.clock.setOnNow(func() {
		if reads++; reads == 2 {
			cancel()
		}
	})
	_, err := Ingest(ctx, f.st, Report{ClusterID: c.ID, Status: api.AgentStatus{
		NodeCount: 5, ApplyError: "boom", Endpoints: []api.EndpointStatus{epStatus(a.ID, api.PhaseReady, 1, "")},
	}})
	f.clock.setOnNow(nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, reads, "the facts update ran; the event insert failed")

	got := f.get(c.ID)
	require.Zero(t, got.NodeCount)
	require.Empty(t, got.ApplyError)
	require.Nil(t, got.LastSeenAt)
	require.Equal(t, api.PhasePending, f.ep(a.ID).Phase)
	require.Empty(t, f.events(store.EventClusterApplyError))
}

func TestTruncateUTF8(t *testing.T) {
	require.Equal(t, "abc", truncateUTF8("abc", 5))
	require.Equal(t, "ab", truncateUTF8("abc", 2))
	require.Equal(t, "", truncateUTF8("é", 1), "never half a character")
	require.Equal(t, "aé", truncateUTF8("aéb", 3))
	require.Equal(t, "a", truncateUTF8("aéb", 2))
	require.Equal(t, "", truncateUTF8("abc", 0))
}
