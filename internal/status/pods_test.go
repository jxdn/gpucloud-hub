package status

import (
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// podFixture is a connected cluster with one live 2-GPU pod of alice.
type podFixture struct {
	*fixture
	c     store.Cluster
	owner store.User
	pod   store.Pod
}

func newPodFixture(t *testing.T) *podFixture {
	t.Helper()
	f := &podFixture{fixture: newFixture(t)}
	f.c = f.cluster("edge-1", api.ClusterConnected)
	u, err := f.st.CreateUser(f.ctx, store.NewUser{ID: ids.NewUserID(), ProviderID: "local", Username: "alice", Role: api.RoleUser, PasswordHash: "x"})
	require.NoError(t, err)
	f.owner = u
	f.pod = f.newPod("pod-aaaaaaaaaa", "a")
	return f
}

func (f *podFixture) newPod(id, name string) store.Pod {
	f.t.Helper()
	p, err := f.st.CreatePod(f.ctx, store.NewPod{
		ID: id, OwnerID: f.owner.ID, OwnerProvider: "local", OwnerUsername: "alice", ClusterID: f.c.ID, Name: name,
		Template: "pytorch", Image: "img", Model: api.GPUModelA40, GPUProduct: "NVIDIA-A40", GPUs: 2, DiskGiB: 20,
		StorageClass: "local-path", CPU: "8", Memory: "64Gi",
	})
	require.NoError(f.t, err)
	return p
}

// report ingests a podsSupported report at the cluster's current desired revision.
func (f *podFixture) report(pods []api.PodStatus, present []string, namespaces ...string) Result {
	f.t.Helper()
	rev := f.get(f.c.ID).DesiredRevision
	res, err := Ingest(f.ctx, f.st, Report{ClusterID: f.c.ID, IP: testIP, Status: api.AgentStatus{
		AgentVersion: "v0.9.0", AppliedRevision: rev, Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{},
		PodsSupported: true, Pods: pods, PresentPodIDs: present, PresentNamespaces: namespaces,
		Nodes: []api.NodeInventory{{Name: "gpu-1", Ready: true, GPUProduct: "NVIDIA-A40", GPUAllocatable: 2}},
	}})
	require.NoError(f.t, err)
	return res
}

func (f *podFixture) podRow(id string) store.Pod {
	f.t.Helper()
	p, err := f.st.GetPod(f.ctx, id)
	require.NoError(f.t, err)
	return p
}

func (f *podFixture) intervals() []store.PodInterval {
	f.t.Helper()
	ivs, err := f.st.ListPodIntervals(f.ctx, "", f.pod.ID, false)
	require.NoError(f.t, err)
	return ivs
}

func (f *podFixture) podEvents(typ string) []api.Event {
	f.t.Helper()
	evs, err := f.st.ListEvents(f.ctx, store.EventFilter{PodID: f.pod.ID, Type: typ})
	require.NoError(f.t, err)
	return evs
}

func tp(t time.Time) *time.Time { return &t }

func TestIngestPodPhasesAndEvents(t *testing.T) {
	f := newPodFixture(t)
	now := f.clock.Now()

	res := f.report(nil, nil)
	require.Equal(t, store.MsgPodWaitingForAgent, f.podRow(f.pod.ID).Message)
	require.Zero(t, res.PodPhaseChanges)
	inv, err := f.st.GetPodInventory(f.ctx, f.c.ID)
	require.NoError(t, err)
	require.True(t, inv.PodsSupported)
	require.Len(t, inv.Nodes, 1)

	res = f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, Node: "gpu-1", UID: "u1",
		ScheduledAt: tp(now), RunningAt: tp(now)}}, []string{f.pod.ID})
	require.Equal(t, 1, res.PodPhaseChanges)
	p := f.podRow(f.pod.ID)
	require.Equal(t, api.PodRunning, p.Phase)
	require.Equal(t, "gpu-1", p.Node)
	require.Equal(t, "u1", p.UID)
	evs := f.podEvents(store.EventPodPhaseChanged)
	require.Equal(t, "Pending → Running", evs[0].Message)
	require.Equal(t, store.AgentActor(f.c.ID), evs[0].Actor)

	// The same report again: no new event.
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, Node: "gpu-1", UID: "u1",
		ScheduledAt: tp(now), RunningAt: tp(now)}}, []string{f.pod.ID})
	require.Len(t, f.podEvents(store.EventPodPhaseChanged), 1)

	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodFailed, UID: "u1", Message: "back-off",
		LastTermination: "OOMKilled", ScheduledAt: tp(now)}}, []string{f.pod.ID})
	require.Contains(t, f.podEvents(store.EventPodPhaseChanged)[0].Message, "Running → Failed: OOMKilled; back-off")
	require.Len(t, f.podEvents(store.EventPodFailed), 1)

	// Statuses of unknown pods are ignored.
	f.report([]api.PodStatus{{ID: "pod-zzzzzzzzzz", Phase: api.PodRunning}}, nil)
}

func TestIngestLedger(t *testing.T) {
	f := newPodFixture(t)
	t0 := f.clock.Now()

	// Scheduled before the pod was created: clamped to created_at.
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodPulling, UID: "u1", Node: "gpu-1",
		ScheduledAt: tp(t0.Add(-time.Hour))}}, []string{f.pod.ID})
	ivs := f.intervals()
	require.Len(t, ivs, 1)
	require.Equal(t, f.pod.CreatedAt, ivs[0].ScheduledAt)
	require.Nil(t, ivs[0].EndedAt)
	require.Equal(t, 2, ivs[0].GPUs)

	// Running later; a running time in the future is clamped to now.
	f.clock.advance(time.Minute)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", Node: "gpu-1",
		ScheduledAt: tp(t0), RunningAt: tp(t0.Add(time.Hour))}}, []string{f.pod.ID})
	require.Equal(t, t0.Add(time.Minute), *f.intervals()[0].RunningAt)

	// Disconnected for a while: the interval stays open, and the next report continues it.
	f.clock.advance(time.Hour)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", ScheduledAt: tp(t0)}}, []string{f.pod.ID})
	require.Nil(t, f.intervals()[0].EndedAt)

	// A restart: the new UID opens a new interval and closes the old one now.
	f.clock.advance(time.Minute)
	t1 := f.clock.Now()
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u2", Node: "gpu-2", ScheduledAt: tp(t1)}}, []string{f.pod.ID})
	ivs = f.intervals()
	require.Len(t, ivs, 2)
	require.Equal(t, t1, *ivs[0].EndedAt)
	require.Equal(t, "gpu-2", ivs[1].Node)
	require.Nil(t, ivs[1].EndedAt)

	// Stopping: the agent's endedAt closes it.
	f.clock.advance(time.Minute)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodStopping, UID: "u2", ScheduledAt: tp(t1),
		EndedAt: tp(t1.Add(30 * time.Second))}}, []string{f.pod.ID})
	require.Equal(t, t1.Add(30*time.Second), *f.intervals()[1].EndedAt)

	// GPU seconds: 2 GPUs × (t1 − created) + 2 × 30 s.
	want := 2*int64(t1.Sub(f.pod.CreatedAt)/time.Second) + 2*30
	require.Equal(t, want, f.podRow(f.pod.ID).GPUSeconds)

	// A Stopped report, or a pod that vanished, closes at the report time.
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u3", ScheduledAt: tp(f.clock.Now())}}, []string{f.pod.ID})
	f.clock.advance(time.Minute)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodStopped}}, []string{f.pod.ID})
	require.Equal(t, f.clock.Now(), *f.intervals()[2].EndedAt)

	other := f.newPod("pod-bbbbbbbbbb", "b")
	f.report([]api.PodStatus{{ID: other.ID, Phase: api.PodRunning, UID: "v1", ScheduledAt: tp(f.clock.Now())}}, []string{other.ID})
	f.clock.advance(time.Minute)
	f.report(nil, nil)
	ivs, err := f.st.ListPodIntervals(f.ctx, "", other.ID, false)
	require.NoError(t, err)
	require.Equal(t, f.clock.Now(), *ivs[0].EndedAt, "neither reported nor present")
}

func TestIngestPodOpsAndHardDelete(t *testing.T) {
	f := newPodFixture(t)
	ns := "hub-" + f.owner.ID
	now := f.clock.Now()
	running := []api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", ScheduledAt: tp(now)}}
	f.report(running, []string{f.pod.ID}, ns)

	_, err := f.st.RestartPod(f.ctx, f.pod.ID)
	require.NoError(t, err)

	// Not yet applied: nothing is dropped.
	rev := f.get(f.c.ID).DesiredRevision
	_, err = Ingest(f.ctx, f.st, Report{ClusterID: f.c.ID, Status: api.AgentStatus{
		AppliedRevision: rev - 1, Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{},
		PodsSupported: true, Pods: []api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u2"}}, PresentPodIDs: []string{f.pod.ID},
	}})
	require.NoError(t, err)
	ops, err := f.st.ListPodOps(f.ctx, f.c.ID)
	require.NoError(t, err)
	require.Len(t, ops, 1)

	// Applied, same UID: the restart hasn't happened yet.
	res := f.report(running, []string{f.pod.ID}, ns)
	require.Zero(t, res.PodOpsDropped)
	// A new UID confirms it, and the drop bumps the revision.
	before := f.get(f.c.ID).DesiredRevision
	res = f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u2", ScheduledAt: tp(now)}}, []string{f.pod.ID}, ns)
	require.Equal(t, 1, res.PodOpsDropped)
	require.Equal(t, before+1, f.get(f.c.ID).DesiredRevision)

	// Destroy the only pod: PVC and namespace tombstones.
	_, _, _, err = f.st.DestroyPod(f.ctx, f.pod.ID)
	require.NoError(t, err)
	res = f.report(nil, []string{f.pod.ID}, ns) // still there
	require.Empty(t, res.PodsDeleted)
	require.Zero(t, res.PodOpsDropped)
	require.Equal(t, api.PodDeleting, f.podRow(f.pod.ID).Phase, "a deleting row keeps its phase")

	res = f.report(nil, nil, ns) // the PVC and StatefulSet are gone, the namespace isn't yet
	require.Equal(t, []string{f.pod.ID}, res.PodsDeleted)
	require.Equal(t, 1, res.PodOpsDropped)
	_, err = f.st.GetPod(f.ctx, f.pod.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Len(t, f.podEvents(store.EventPodDeleted), 1)
	for _, iv := range f.intervals() {
		require.NotNil(t, iv.EndedAt, "hard delete closes the ledger")
	}

	res = f.report(nil, nil)
	require.Equal(t, 1, res.PodOpsDropped, "the namespace is gone")
	ops, err = f.st.ListPodOps(f.ctx, f.c.ID)
	require.NoError(t, err)
	require.Empty(t, ops)
}

// The gate (brief §8): a report without podsSupported changes nothing
// pod-related, even after a normal one, except the stored flag itself.
func TestIngestWithoutPodsSupportedChangesNoPods(t *testing.T) {
	f := newPodFixture(t)
	ns := "hub-" + f.owner.ID
	now := f.clock.Now()
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", ScheduledAt: tp(now)}}, []string{f.pod.ID}, ns)
	gone := f.newPod("pod-bbbbbbbbbb", "b")
	_, _, _, err := f.st.DestroyPod(f.ctx, gone.ID)
	require.NoError(t, err)

	invBefore, err := f.st.GetPodInventory(f.ctx, f.c.ID)
	require.NoError(t, err)
	opsBefore, err := f.st.ListPodOps(f.ctx, f.c.ID)
	require.NoError(t, err)
	podsBefore, err := f.st.ListPods(f.ctx, store.PodFilter{})
	require.NoError(t, err)
	ivsBefore := f.intervals()
	revBefore := f.get(f.c.ID).DesiredRevision

	f.clock.advance(time.Hour)
	res, err := Ingest(f.ctx, f.st, Report{ClusterID: f.c.ID, Status: api.AgentStatus{
		AgentVersion: "v0.9.0", AppliedRevision: revBefore, NodeCount: 3,
		Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{},
	}})
	require.NoError(t, err)
	require.Empty(t, res.PodsDeleted)
	require.Zero(t, res.PodOpsDropped)
	require.Equal(t, 3, f.get(f.c.ID).NodeCount, "the cluster facts still count")

	inv, err := f.st.GetPodInventory(f.ctx, f.c.ID)
	require.NoError(t, err)
	require.False(t, inv.PodsSupported, "the flag is stored, for offers")
	inv.PodsSupported = true
	require.Equal(t, invBefore, inv, "the previous nodes and StorageClasses are kept")
	ops, err := f.st.ListPodOps(f.ctx, f.c.ID)
	require.NoError(t, err)
	require.Equal(t, opsBefore, ops)
	podsAfter, err := f.st.ListPods(f.ctx, store.PodFilter{})
	require.NoError(t, err)
	require.Len(t, podsAfter, len(podsBefore))
	for i := range podsAfter {
		podsAfter[i].GPUSeconds, podsBefore[i].GPUSeconds = 0, 0 // the open interval grows with time
	}
	require.Equal(t, podsBefore, podsAfter)
	require.Equal(t, ivsBefore, f.intervals(), "open intervals stay open")
	require.Equal(t, revBefore, f.get(f.c.ID).DesiredRevision)
}

func (f *podFixture) diskIntervals(podID string) []store.DiskInterval {
	f.t.Helper()
	ivs, err := f.st.ListDiskIntervals(f.ctx, store.LedgerFilter{PodIDs: []string{podID}})
	require.NoError(f.t, err)
	return ivs
}

// The disk ledger (spec 13 §10.1): open while the PVC exists, whatever the
// pod's phase; a disconnect or a hub restart changes nothing; it closes when
// the PVC is gone, on hard delete and on cluster delete.
func TestIngestDiskLedger(t *testing.T) {
	f := newPodFixture(t)
	t0 := f.clock.Now()
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", ScheduledAt: tp(t0)}}, []string{f.pod.ID})
	ivs := f.diskIntervals(f.pod.ID)
	require.Len(t, ivs, 1)
	require.Equal(t, t0, ivs[0].StartedAt)
	require.Equal(t, 20, ivs[0].SizeGiB)
	require.Equal(t, "a", ivs[0].PodName)
	require.Equal(t, f.owner.ID, ivs[0].OwnerID)
	require.Nil(t, ivs[0].EndedAt)

	// Stopped: the GPU interval closes, the disk keeps costing.
	f.clock.advance(time.Minute)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodStopped}}, []string{f.pod.ID})
	require.NotNil(t, f.intervals()[0].EndedAt)
	require.Len(t, f.diskIntervals(f.pod.ID), 1)
	require.Nil(t, f.diskIntervals(f.pod.ID)[0].EndedAt)

	// Agent disconnect, then a hub restart: both ledgers stay as they were.
	require.NoError(t, f.st.SetClusterStatus(f.ctx, f.c.ID, api.ClusterDisconnected))
	f.clock.advance(time.Hour)
	f.reopen()
	require.Nil(t, f.diskIntervals(f.pod.ID)[0].EndedAt)
	// A report without podsSupported (an older agent) doesn't touch it either.
	_, err := Ingest(f.ctx, f.st, Report{ClusterID: f.c.ID, IP: testIP, Status: api.AgentStatus{
		AppliedRevision: f.get(f.c.ID).DesiredRevision, Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{}}})
	require.NoError(t, err)
	require.Nil(t, f.diskIntervals(f.pod.ID)[0].EndedAt)
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodStopped}}, []string{f.pod.ID})
	require.Len(t, f.diskIntervals(f.pod.ID), 1, "the next report continues the same interval")

	// Destroy: open while the PVC is still present, closed once it's gone.
	_, _, _, err = f.st.DestroyPod(f.ctx, f.pod.ID)
	require.NoError(t, err)
	f.clock.advance(time.Minute)
	f.report(nil, []string{f.pod.ID})
	require.Nil(t, f.diskIntervals(f.pod.ID)[0].EndedAt)
	f.clock.advance(time.Minute)
	gone := f.clock.Now()
	f.report(nil, nil)
	ivs = f.diskIntervals(f.pod.ID)
	require.Len(t, ivs, 1)
	require.Equal(t, gone, *ivs[0].EndedAt)

	// Another pod's PVC vanishing (no destroy) closes it too.
	b := f.newPod("pod-bbbbbbbbbb", "b")
	f.report(nil, []string{b.ID})
	require.Nil(t, f.diskIntervals(b.ID)[0].EndedAt)
	f.clock.advance(time.Minute)
	f.report(nil, nil)
	require.Equal(t, f.clock.Now(), *f.diskIntervals(b.ID)[0].EndedAt)
}

func TestDiskLedgerHardAndClusterDelete(t *testing.T) {
	f := newPodFixture(t)
	b := f.newPod("pod-bbbbbbbbbb", "b")
	now := f.clock.Now()
	f.report([]api.PodStatus{{ID: f.pod.ID, Phase: api.PodRunning, UID: "u1", ScheduledAt: tp(now)},
		{ID: b.ID, Phase: api.PodRunning, UID: "v1", ScheduledAt: tp(now)}}, []string{f.pod.ID, b.ID})

	// Hard delete closes the disk, whatever the agent last reported.
	f.clock.advance(time.Minute)
	_, _, hard, err := f.st.DestroyPod(f.ctx, f.pod.ID)
	require.NoError(t, err)
	if !hard {
		require.NoError(t, f.st.HardDeletePod(f.ctx, f.pod.ID))
	}
	require.Equal(t, f.clock.Now(), *f.diskIntervals(f.pod.ID)[0].EndedAt)

	// Cluster delete closes both ledgers of what's left.
	f.clock.advance(time.Minute)
	require.NoError(t, f.st.DeleteCluster(f.ctx, f.c.ID))
	require.Equal(t, f.clock.Now(), *f.diskIntervals(b.ID)[0].EndedAt)
	var gpu []store.PodInterval
	gpu, err = f.st.ListGPUIntervals(f.ctx, store.LedgerFilter{PodIDs: []string{b.ID}})
	require.NoError(t, err)
	require.Len(t, gpu, 1)
	require.Equal(t, f.clock.Now(), *gpu[0].EndedAt)
}
