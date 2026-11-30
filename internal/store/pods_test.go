package store

import (
	"context"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"
)

func mustOwner(t *testing.T, s *Store, username string, role api.Role) User {
	t.Helper()
	u, err := s.CreateUser(context.Background(), NewUser{
		ID: ids.NewUserID(), ProviderID: api.ProviderLocal, Username: username, Role: role, PasswordHash: "x",
	})
	require.NoError(t, err)
	return u
}

func newPod(id string, owner User, clusterID, name string) NewPod {
	return NewPod{
		ID: id, OwnerID: owner.ID, OwnerProvider: owner.ProviderID, OwnerUsername: owner.Username,
		ClusterID: clusterID, Name: name, Template: "pytorch", Image: "pytorch/pytorch:x",
		Model: api.GPUModelA40, GPUProduct: "NVIDIA-A40", GPUs: 2, DiskGiB: 20, StorageClass: "local-path", CPU: "8", Memory: "64Gi",
	}
}

func mustPod(t *testing.T, s *Store, p NewPod) Pod {
	t.Helper()
	out, err := s.CreatePod(context.Background(), p)
	require.NoError(t, err)
	return out
}

func podOps(t *testing.T, s *Store, clusterID string) []string {
	t.Helper()
	ops, err := s.ListPodOps(context.Background(), clusterID)
	require.NoError(t, err)
	var out []string
	for _, op := range ops {
		out = append(out, string(op.Kind)+" "+op.Namespace+"/"+op.Name+" "+op.UID)
	}
	return out
}

func TestPodCreateRoundTripsAndBumps(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	f.notes.Take()

	in := newPod("pod-aaaaaaaaaa", alice, c.ID, "train")
	in.Template, in.JupyterToken = "jupyter-pytorch", "0123456789abcdef0123456789abcdef"
	in.Env = map[string]string{"A": "b"}
	in.Ports = []api.PodPort{{Port: 8888, Name: "jupyter"}}
	in.Args = []string{"start-notebook.py"}
	p := mustPod(t, f.s, in)
	require.EqualValues(t, 2, revision(t, f.s, c.ID))
	require.Equal(t, []string{c.ID}, f.notes.Take())

	require.Equal(t, "edge-1", p.ClusterName)
	require.Equal(t, "alice", p.OwnerName)
	require.Equal(t, "hub:local:alice", p.KubeUser())
	require.Equal(t, "hub-"+alice.ID, p.Namespace())
	require.Equal(t, api.PodDesiredRunning, p.Desired)
	require.Equal(t, api.PodPending, p.Phase)
	require.Equal(t, MsgPodWaitingForAgent, p.Message)
	require.Equal(t, in.Env, p.Env)
	require.Equal(t, in.Ports, p.Ports)
	require.Equal(t, in.Args, p.Args)
	require.Nil(t, p.Command)
	require.Equal(t, in.JupyterToken, p.JupyterToken)
	require.Zero(t, p.GPUSeconds)
	require.Equal(t, "local-path", p.StorageClass)

	// The owner's names are unique among live pods; another owner may reuse one.
	_, err := f.s.CreatePod(ctx, newPod("pod-bbbbbbbbbb", alice, c.ID, "train"))
	require.ErrorIs(t, err, ErrConflict)
	bob := mustOwner(t, f.s, "bob", api.RoleOperator)
	mustPod(t, f.s, newPod("pod-bbbbbbbbbb", bob, c.ID, "train"))

	_, err = f.s.CreatePod(ctx, newPod("pod-cccccccccc", alice, "c-zzzzzzzzzz", "x"))
	require.ErrorIs(t, err, ErrNotFound)

	// A disconnected cluster: the pod waits.
	c2 := mustCluster(t, f.s, "edge-2")
	p2 := mustPod(t, f.s, newPod("pod-dddddddddd", alice, c2.ID, "later"))
	require.Equal(t, MsgPodClusterNotConnected, p2.Message)

	all, err := f.s.ListPods(ctx, PodFilter{})
	require.NoError(t, err)
	require.Len(t, all, 3)
	mine, err := f.s.ListPods(ctx, PodFilter{OwnerID: alice.ID})
	require.NoError(t, err)
	require.Len(t, mine, 2)
	onEdge1, err := f.s.ListPods(ctx, PodFilter{ClusterID: c.ID})
	require.NoError(t, err)
	require.Equal(t, "alice", onEdge1[0].OwnerName, "sorted by owner")
	require.Equal(t, "bob", onEdge1[1].OwnerName)
}

func TestPodStopStartRestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	p := mustPod(t, f.s, newPod("pod-aaaaaaaaaa", alice, c.ID, "train"))
	rev := revision(t, f.s, c.ID)

	// Restart needs a running pod with a known UID.
	_, err := f.s.RestartPod(ctx, p.ID)
	require.ErrorIs(t, err, ErrPodNotRunning)
	at := time.Date(2026, 11, 27, 10, 0, 30, 0, time.UTC)
	require.NoError(t, f.s.UpdatePodStatus(ctx, p.ID, PodStatusUpdate{
		Phase: api.PodRunning, Node: "gpu-1", UID: "uid-1", ScheduledAt: &at, RunningAt: &at,
	}))
	got, err := f.s.GetPod(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, "uid-1", got.UID)
	require.Equal(t, at, *got.ScheduledAt)

	_, err = f.s.RestartPod(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, rev+1, revision(t, f.s, c.ID))
	ns := "hub-" + alice.ID
	require.Equal(t, []string{"restart " + ns + "/pod-aaaaaaaaaa uid-1"}, podOps(t, f.s, c.ID))

	_, changed, err := f.s.SetPodDesired(ctx, p.ID, api.PodDesiredStopped)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, rev+2, revision(t, f.s, c.ID))
	_, changed, err = f.s.SetPodDesired(ctx, p.ID, api.PodDesiredStopped)
	require.NoError(t, err)
	require.False(t, changed, "idempotent")
	require.Equal(t, rev+2, revision(t, f.s, c.ID))

	got, changed, err = f.s.SetPodDesired(ctx, p.ID, api.PodDesiredRunning)
	require.NoError(t, err)
	require.True(t, changed)
	require.Nil(t, got.ScheduledAt, "a started pod waits for a GPU again")
	require.Equal(t, rev+3, revision(t, f.s, c.ID))

	_, _, err = f.s.SetPodDesired(ctx, "pod-zzzzzzzzzz", api.PodDesiredStopped)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestPodDestroyTombstones(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	ns := "hub-" + alice.ID
	a := mustPod(t, f.s, newPod("pod-aaaaaaaaaa", alice, c.ID, "a"))
	b := mustPod(t, f.s, newPod("pod-bbbbbbbbbb", alice, c.ID, "b"))
	rev := revision(t, f.s, c.ID)

	got, already, hard, err := f.s.DestroyPod(ctx, a.ID)
	require.NoError(t, err)
	require.False(t, already)
	require.False(t, hard)
	require.True(t, got.Deleting)
	require.Equal(t, api.PodDeleting, got.Phase)
	require.Equal(t, rev+1, revision(t, f.s, c.ID))
	require.Equal(t, []string{"pvc " + ns + "/pod-aaaaaaaaaa-data "}, podOps(t, f.s, c.ID), "b still needs the namespace")

	_, already, _, err = f.s.DestroyPod(ctx, a.ID)
	require.NoError(t, err)
	require.True(t, already)
	require.Equal(t, rev+1, revision(t, f.s, c.ID), "nothing new")
	_, _, err = f.s.SetPodDesired(ctx, a.ID, api.PodDesiredStopped)
	require.ErrorIs(t, err, ErrPodDeleting)

	// The name is free again while a is being deleted.
	mustPod(t, f.s, newPod("pod-cccccccccc", alice, c.ID, "a"))
	_, _, _, err = f.s.DestroyPod(ctx, "pod-cccccccccc")
	require.NoError(t, err)
	_, _, _, err = f.s.DestroyPod(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, []string{
		"namespace " + ns + "/" + ns + " ",
		"pvc " + ns + "/pod-aaaaaaaaaa-data ",
		"pvc " + ns + "/pod-bbbbbbbbbb-data ",
		"pvc " + ns + "/pod-cccccccccc-data ",
	}, podOps(t, f.s, c.ID), "the last pod adds the namespace tombstone")

	// A new pod withdraws the namespace tombstone.
	mustPod(t, f.s, newPod("pod-dddddddddd", alice, c.ID, "d"))
	require.Len(t, podOps(t, f.s, c.ID), 3)

	// Hard delete removes only deleting rows.
	require.ErrorIs(t, f.s.HardDeletePod(ctx, "pod-dddddddddd"), ErrNotFound)
	require.NoError(t, f.s.HardDeletePod(ctx, a.ID))
	_, err = f.s.GetPod(ctx, a.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestPodDestroyOnNeverConnectedClusterIsImmediate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := mustCluster(t, f.s, "edge-1") // Pending
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	p := mustPod(t, f.s, newPod("pod-aaaaaaaaaa", alice, c.ID, "a"))
	_, _, hard, err := f.s.DestroyPod(ctx, p.ID)
	require.NoError(t, err)
	require.True(t, hard)
	_, err = f.s.GetPod(ctx, p.ID)
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, podOps(t, f.s, c.ID))
}

func TestPodLedgerAndGPUSeconds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	p := mustPod(t, f.s, newPod("pod-aaaaaaaaaa", alice, c.ID, "a")) // 2 GPUs

	t0 := f.s.Now()
	iv := PodInterval{PodID: p.ID, PodUID: "u1", OwnerID: alice.ID, ClusterID: c.ID, Node: "n", GPUs: 2, ScheduledAt: t0}
	ok, err := f.s.OpenPodInterval(ctx, iv)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = f.s.OpenPodInterval(ctx, iv)
	require.NoError(t, err)
	require.False(t, ok, "one interval per UID")
	require.NoError(t, f.s.SetPodIntervalRunning(ctx, p.ID, "u1", t0.Add(5*time.Second)))
	require.NoError(t, f.s.ClosePodInterval(ctx, p.ID, "u1", t0.Add(100*time.Second)))
	require.NoError(t, f.s.ClosePodInterval(ctx, p.ID, "u1", t0.Add(500*time.Second)), "closed stays closed")

	// A second, open interval counts up to now.
	iv2 := iv
	iv2.PodUID, iv2.ScheduledAt = "u2", t0.Add(200*time.Second)
	_, err = f.s.OpenPodInterval(ctx, iv2)
	require.NoError(t, err)

	ivs, err := f.s.ListPodIntervals(ctx, "", p.ID, false)
	require.NoError(t, err)
	require.Len(t, ivs, 2)
	require.Equal(t, t0.Add(100*time.Second), *ivs[0].EndedAt)
	require.Equal(t, t0.Add(5*time.Second), *ivs[0].RunningAt)
	open, err := f.s.ListPodIntervals(ctx, c.ID, "", true)
	require.NoError(t, err)
	require.Len(t, open, 1)

	got, err := f.s.GetPod(ctx, p.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2*100, got.GPUSeconds, "the open interval started after now")

	// Closing before it was scheduled clamps to zero length.
	require.NoError(t, f.s.ClosePodInterval(ctx, p.ID, "u2", t0))
	ivs, err = f.s.ListPodIntervals(ctx, "", p.ID, false)
	require.NoError(t, err)
	require.Equal(t, ivs[1].ScheduledAt, *ivs[1].EndedAt)

	// Deleting the cluster closes open intervals and keeps the ledger.
	iv3 := iv
	iv3.PodUID, iv3.ScheduledAt = "u3", t0.Add(-time.Hour)
	_, err = f.s.OpenPodInterval(ctx, iv3)
	require.NoError(t, err)
	require.NoError(t, f.s.DeleteCluster(ctx, c.ID))
	ivs, err = f.s.ListPodIntervals(ctx, "", p.ID, false)
	require.NoError(t, err)
	require.Len(t, ivs, 3)
	for _, iv := range ivs {
		require.NotNil(t, iv.EndedAt, iv.PodUID)
	}
}

func TestPodOrphaningD8(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	alice := mustOwner(t, f.s, "alice", api.RoleUser)
	p := mustPod(t, f.s, newPod("pod-aaaaaaaaaa", alice, c.ID, "a"))
	rev := revision(t, f.s, c.ID)
	f.notes.Take()

	_, err := f.s.DisableUser(ctx, alice.ID)
	require.NoError(t, err)
	got, err := f.s.GetPod(ctx, p.ID)
	require.NoError(t, err)
	require.True(t, got.Orphaned)
	require.Equal(t, api.PodDesiredStopped, got.Desired)
	require.Equal(t, rev+1, revision(t, f.s, c.ID))
	require.Equal(t, []string{c.ID}, f.notes.Take())
	evs, err := f.s.ListEvents(ctx, EventFilter{PodID: p.ID})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	require.Equal(t, EventPodOrphaned, evs[0].Type)
	require.Contains(t, evs[0].Message, "disabled")

	_, _, err = f.s.SetPodDesired(ctx, p.ID, api.PodDesiredRunning)
	require.ErrorIs(t, err, ErrPodOrphaned, "admins destroy orphaned pods")

	// Enabling clears orphaned; the pod stays stopped.
	require.NoError(t, f.s.SetUserDisabled(ctx, alice.ID, false))
	got, err = f.s.GetPod(ctx, p.ID)
	require.NoError(t, err)
	require.False(t, got.Orphaned)
	require.Equal(t, api.PodDesiredStopped, got.Desired)
	require.Equal(t, rev+2, revision(t, f.s, c.ID))

	// A role change to viewer orphans; back to user un-orphans.
	require.NoError(t, f.s.SetUserRole(ctx, alice.ID, api.RoleViewer))
	got, _ = f.s.GetPod(ctx, p.ID)
	require.True(t, got.Orphaned)
	require.NoError(t, f.s.SetUserDisabled(ctx, alice.ID, false), "enabling a viewer keeps the pods orphaned")
	got, _ = f.s.GetPod(ctx, p.ID)
	require.True(t, got.Orphaned)
	require.NoError(t, f.s.SetUserRole(ctx, alice.ID, api.RoleUser))
	got, _ = f.s.GetPod(ctx, p.ID)
	require.False(t, got.Orphaned)

	// An unchanged role and no pods to change: no bump.
	rev = revision(t, f.s, c.ID)
	require.NoError(t, f.s.SetUserRole(ctx, alice.ID, api.RoleOperator))
	require.Equal(t, rev, revision(t, f.s, c.ID))

	// Deleting the user keeps the pods, orphaned.
	_, _, err = f.s.SetPodDesired(ctx, p.ID, api.PodDesiredRunning)
	require.NoError(t, err)
	require.NoError(t, f.s.DeleteUser(ctx, alice.ID))
	got, err = f.s.GetPod(ctx, p.ID)
	require.NoError(t, err)
	require.True(t, got.Orphaned)
	require.Equal(t, api.PodDesiredStopped, got.Desired)
}

func TestPodSettingsAndInventory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c := connected(t, f.s, "edge-1")
	rev := revision(t, f.s, c.ID)

	s, err := f.s.GetPodSettings(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, api.ClusterPodSettings{MaxDiskGiB: api.DefaultPodMaxDiskGiB}, s)
	_, err = f.s.GetPodSettings(ctx, "c-zzzzzzzzzz")
	require.ErrorIs(t, err, ErrNotFound)

	want := api.ClusterPodSettings{StorageClass: "fast", RuntimeClassName: "nvidia", PodEgressAllowCIDRs: []string{"10.1.0.0/16"}}
	by := api.Event{Actor: "local:admin", IP: "10.0.0.9"}
	got, changed, err := f.s.SetPodSettings(ctx, c.ID, want, by)
	require.NoError(t, err)
	require.Equal(t, []string{"storageClass", "runtimeClassName", "podEgressAllowCidrs"}, changed)
	want.MaxDiskGiB = api.DefaultPodMaxDiskGiB
	require.Equal(t, want, got)
	require.Equal(t, rev+1, revision(t, f.s, c.ID))
	s, err = f.s.GetPodSettings(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, want, s)
	evs, err := f.s.ListEvents(ctx, EventFilter{Type: EventClusterPodSettingsUpdated})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	require.Equal(t, "pod settings changed: storageClass, runtimeClassName, podEgressAllowCidrs", evs[0].Message)
	require.Equal(t, c.ID, evs[0].ClusterID)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, "10.0.0.9", evs[0].IP)

	// The same settings again: no change, no event, no bump.
	_, changed, err = f.s.SetPodSettings(ctx, c.ID, want, by)
	require.NoError(t, err)
	require.Empty(t, changed)
	require.Equal(t, rev+1, revision(t, f.s, c.ID))
	want.HTTPProxy, want.MaxDiskGiB = "http://proxy:3128", 0 // 0 = the default, unchanged
	_, changed, err = f.s.SetPodSettings(ctx, c.ID, want, by)
	require.NoError(t, err)
	require.Equal(t, []string{"httpProxy"}, changed)
	evs, err = f.s.ListEvents(ctx, EventFilter{Type: EventClusterPodSettingsUpdated})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	_, _, err = f.s.SetPodSettings(ctx, "c-zzzzzzzzzz", want, by)
	require.ErrorIs(t, err, ErrNotFound)

	inv, err := f.s.GetPodInventory(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, PodInventory{}, inv)
	in := PodInventory{PodsSupported: true,
		Nodes:          []api.NodeInventory{{Name: "n", Ready: true, GPUProduct: "NVIDIA-A40", GPUAllocatable: 2}},
		StorageClasses: []api.StorageClassInfo{{Name: "standard", Default: true}}}
	require.NoError(t, f.s.SetPodInventory(ctx, c.ID, in))
	inv, err = f.s.GetPodInventory(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, in, inv)
	require.ErrorIs(t, f.s.SetPodInventory(ctx, "c-zzzzzzzzzz", in), ErrNotFound)
}
