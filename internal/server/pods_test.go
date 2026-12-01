package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

const testH100 = "NVIDIA-H100-80GB-HBM3"

// podHub is a hub with a connected GPU cluster and one token per role.
type podHub struct {
	*testHub
	cluster store.Cluster
	alice   store.User // user
	tokens  map[string]string
}

func newPodHub(t *testing.T, opts ...func(*config.Config)) *podHub {
	t.Helper()
	h := &podHub{testHub: newTestHub(t, opts...), tokens: map[string]string{}}
	ctx := context.Background()
	c, err := h.st.CreateCluster(ctx, store.NewCluster{ID: ids.NewClusterID(), Name: "edge-1", TokenHash: "h"})
	require.NoError(t, err)
	require.NoError(t, h.st.SetClusterStatus(ctx, c.ID, api.ClusterConnected))
	require.NoError(t, h.st.SetPodInventory(ctx, c.ID, store.PodInventory{
		PodsSupported: true,
		Nodes: []api.NodeInventory{{
			Name: "gpu-1", Ready: true, GPUProduct: testH100, GPUMemoryMiB: 81559, CUDAMajor: 12, CUDAMinor: 8,
			GPUAllocatable: 8, GPUAllocated: 2, CPUAllocatableMilli: 64000, MemoryAllocatableBytes: 512 << 30,
		}},
		StorageClasses: []api.StorageClassInfo{{Name: "local-path", Default: true, NodeLocal: true}},
	}))
	h.cluster, _ = h.st.GetCluster(ctx, c.ID)
	h.alice = h.addUser(t, "alice", api.RoleUser)
	h.tokens["alice"] = h.newToken(t, h.alice.ID, "t")
	h.tokens["bob"] = h.newToken(t, h.addUser(t, "bob", api.RoleUser).ID, "t")
	h.tokens["op"] = h.newToken(t, h.addUser(t, "op", api.RoleOperator).ID, "t")
	h.tokens["viewer"] = h.newToken(t, h.addUser(t, "viewer", api.RoleViewer).ID, "t")
	h.tokens["admin"] = h.adminToken
	return h
}

func (h *podHub) as(t *testing.T, who, method, path, body string) *http.Response {
	t.Helper()
	return h.send(t, method, path, body, "Authorization", "Bearer "+h.tokens[who])
}

func (h *podHub) createPod(t *testing.T, who string, req api.CreatePodRequest) api.Pod {
	t.Helper()
	resp := h.as(t, who, http.MethodPost, "/api/v1/pods", jsonBody(t, req))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create pod: %d %+v", resp.StatusCode, readAPIError(t, resp))
	}
	return decode[api.Pod](t, resp)
}

func (h *podHub) podReq(name, template string) api.CreatePodRequest {
	return api.CreatePodRequest{ClusterID: h.cluster.ID, Name: name, Template: template, GPUProduct: testH100, GPUs: 2, DiskGiB: 50}
}

func TestPodCreateAndView(t *testing.T) {
	h := newPodHub(t)
	before := h.cluster.DesiredRevision

	p := h.createPod(t, "alice", h.podReq("train", "jupyter-pytorch"))
	require.Equal(t, h.alice.ID, p.OwnerID)
	require.Equal(t, "alice", p.OwnerName)
	require.Equal(t, api.GPUModelH100, p.Model)
	require.Equal(t, "14400m", p.CPU)      // ⌊0.9 × 64000 / 8⌋ × 2
	require.Equal(t, "117964Mi", p.Memory) // ⌊0.9 × 512 GiB / 8⌋ MiB × 2
	require.Len(t, p.JupyterToken, 32)
	require.Equal(t, []api.PodPort{{Port: 8888, Name: "jupyter", PathMode: api.PathKeep}}, p.Ports, "the template's ports")
	require.Equal(t, api.PodPending, p.Phase)
	require.Equal(t, store.MsgPodWaitingForAgent, p.Message)
	rev, err := h.st.DesiredRevision(context.Background(), h.cluster.ID)
	require.NoError(t, err)
	require.Equal(t, before+1, rev)
	evs := h.events(t, store.EventPodCreated)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)

	// Owner and admin see it, with the token; another user gets 404; a viewer 403.
	for _, who := range []string{"alice", "admin"} {
		resp := h.as(t, who, http.MethodGet, "/api/v1/pods/"+p.ID, "")
		require.Equal(t, http.StatusOK, resp.StatusCode, who)
		require.Equal(t, p.JupyterToken, decode[api.Pod](t, resp).JupyterToken)
	}
	for _, who := range []string{"bob", "op"} {
		resp := h.as(t, who, http.MethodGet, "/api/v1/pods/"+p.ID, "")
		require.Equal(t, http.StatusNotFound, resp.StatusCode, who)
		missing := h.as(t, who, http.MethodGet, "/api/v1/pods/pod-zzzzzzzzzz", "")
		require.Equal(t, readAPIError(t, missing).Error[:3], readAPIError(t, resp).Error[:3], "same answer as a missing pod")
	}
	require.Equal(t, http.StatusForbidden, h.as(t, "viewer", http.MethodGet, "/api/v1/pods/"+p.ID, "").StatusCode)
	require.Equal(t, http.StatusForbidden, h.as(t, "viewer", http.MethodPost, "/api/v1/pods", jsonBody(t, h.podReq("v", "pytorch"))).StatusCode)

	// Lists: own pods; all=true is admin only.
	require.Len(t, decode[[]api.Pod](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods", "")), 1)
	require.Empty(t, decode[[]api.Pod](t, h.as(t, "bob", http.MethodGet, "/api/v1/pods", "")))
	require.Equal(t, http.StatusForbidden, h.as(t, "op", http.MethodGet, "/api/v1/pods?all=true", "").StatusCode)
	require.Len(t, decode[[]api.Pod](t, h.as(t, "admin", http.MethodGet, "/api/v1/pods?all=true", "")), 1)
	require.Empty(t, decode[[]api.Pod](t, h.as(t, "admin", http.MethodGet, "/api/v1/pods", "")), "the admin's own")
	require.Equal(t, http.StatusBadRequest, h.as(t, "admin", http.MethodGet, "/api/v1/pods?all=yes", "").StatusCode)

	// Duplicate name.
	resp := h.as(t, "alice", http.MethodPost, "/api/v1/pods", jsonBody(t, h.podReq("train", "pytorch")))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestPodCreateValidation(t *testing.T) {
	h := newPodHub(t)
	check := func(who string, req api.CreatePodRequest, status int, contains string) {
		t.Helper()
		resp := h.as(t, who, http.MethodPost, "/api/v1/pods", jsonBody(t, req))
		require.Equal(t, status, resp.StatusCode)
		require.Contains(t, readAPIError(t, resp).Error, contains)
	}
	r := h.podReq("x", "pytorch")
	r.GPUs = 9
	check("alice", r, 400, "gpus")
	r = h.podReq("x", "pytorch")
	r.GPUProduct = "NVIDIA-A40"
	check("alice", r, 400, "has no NVIDIA-A40 GPUs")
	r = h.podReq("x", "pytorch")
	r.DiskGiB = 500
	check("alice", r, 400, "at most 200 GiB")
	check("alice", h.podReq("x", "nope"), 400, `unknown template "nope"`)
	check("alice", h.podReq("x", "mock"), 400, `unknown template "mock"`)
	r = h.podReq("x", "pytorch")
	r.ClusterID = "c-zzzzzzzzzz"
	check("alice", r, 404, "not found")

	// Custom images: refused for users always, for operators while the switch is off.
	r = h.podReq("x", "custom")
	r.Image = "ubuntu:24.04"
	check("alice", r, 400, "custom images are not allowed")
	check("op", r, 400, "custom images are not allowed")

	// The templates list follows the same rules.
	tpls := decode[[]api.PodTemplate](t, h.as(t, "viewer", http.MethodGet, "/api/v1/pods/templates", ""))
	for _, tpl := range tpls {
		require.False(t, tpl.Custom || tpl.Hidden, tpl.ID)
	}
}

func TestPodCustomImagesWhenAllowed(t *testing.T) {
	h := newPodHub(t, func(c *config.Config) { c.PodsAllowCustomImages = true })
	r := h.podReq("mine", "custom")
	r.Image = "ubuntu:24.04"
	r.Command = []string{"sleep", "infinity"}
	p := h.createPod(t, "op", r)
	require.Equal(t, "ubuntu:24.04", p.Image)
	require.Empty(t, p.JupyterToken)

	resp := h.as(t, "alice", http.MethodPost, "/api/v1/pods", jsonBody(t, r))
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "users never")

	has := func(who string) bool {
		for _, tpl := range decode[[]api.PodTemplate](t, h.as(t, who, http.MethodGet, "/api/v1/pods/templates", "")) {
			if tpl.Custom {
				return true
			}
		}
		return false
	}
	require.True(t, has("op"))
	require.True(t, has("admin"))
	require.False(t, has("alice"))
	require.False(t, has("viewer"))
}

func TestPodLifecycleRoutes(t *testing.T) {
	h := newPodHub(t)
	p := h.createPod(t, "alice", h.podReq("train", "pytorch"))
	path := "/api/v1/pods/" + p.ID

	resp := h.as(t, "alice", http.MethodPost, path+"/stop", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, api.PodDesiredStopped, decode[api.Pod](t, resp).Desired)
	require.Equal(t, http.StatusOK, h.as(t, "alice", http.MethodPost, path+"/stop", "").StatusCode, "idempotent")
	require.Len(t, h.events(t, store.EventPodStopped), 1, "one event")

	resp = h.as(t, "admin", http.MethodPost, path+"/start", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, api.PodDesiredRunning, decode[api.Pod](t, resp).Desired)
	require.Equal(t, "local:admin", h.events(t, store.EventPodStarted)[0].Actor)

	resp = h.as(t, "alice", http.MethodPost, path+"/restart", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodePodNotRunning, readAPIError(t, resp).Code)

	for _, rt := range []string{"/stop", "/start", "/restart"} {
		require.Equal(t, http.StatusNotFound, h.as(t, "bob", http.MethodPost, path+rt, "").StatusCode, rt)
	}
	require.Equal(t, http.StatusNotFound, h.as(t, "bob", http.MethodDelete, path, "").StatusCode)

	resp = h.as(t, "alice", http.MethodDelete, path, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Equal(t, api.PodDeleting, decode[api.Pod](t, resp).Phase)
	require.Equal(t, http.StatusAccepted, h.as(t, "alice", http.MethodDelete, path, "").StatusCode)
	require.Len(t, h.events(t, store.EventPodDeleteRequested), 1)
	resp = h.as(t, "alice", http.MethodPost, path+"/start", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
}

func TestPodOffersAndSettingsRoutes(t *testing.T) {
	h := newPodHub(t)
	offers := decode[[]api.GPUOffer](t, h.as(t, "viewer", http.MethodGet, "/api/v1/pods/offers", ""))
	require.Len(t, offers, 1)
	require.Equal(t, 6, offers[0].GPUFree)

	// A waiting pod takes its GPUs off the offer.
	h.createPod(t, "alice", h.podReq("train", "pytorch"))
	offers = decode[[]api.GPUOffer](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods/offers?model=H100&gpus=2", ""))
	require.Equal(t, 4, offers[0].GPUFree)
	require.Empty(t, decode[[]api.GPUOffer](t, h.as(t, "alice", http.MethodGet, "/api/v1/pods/offers?model=A40", "")))
	require.Equal(t, http.StatusBadRequest, h.as(t, "alice", http.MethodGet, "/api/v1/pods/offers?model=h100", "").StatusCode)

	path := "/api/v1/clusters/" + h.cluster.ID + "/pod-settings"
	got := decode[api.ClusterPodSettings](t, h.as(t, "admin", http.MethodGet, path, ""))
	require.Equal(t, api.DefaultPodMaxDiskGiB, got.MaxDiskGiB)
	resp := h.as(t, "admin", http.MethodPut, path, `{"maxDiskGiB":500,"podEgressAllowCidrs":["10.1.0.0/16"],"runtimeClassName":"nvidia"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 500, decode[api.ClusterPodSettings](t, resp).MaxDiskGiB)
	evs := h.events(t, store.EventClusterPodSettingsUpdated)
	require.Len(t, evs, 1, "spec 13 §5: settings changes are audited")
	require.Equal(t, "pod settings changed: maxDiskGiB, runtimeClassName, podEgressAllowCidrs", evs[0].Message)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, h.cluster.ID, evs[0].ClusterID)
	require.Equal(t, http.StatusBadRequest, h.as(t, "admin", http.MethodPut, path, `{"maxDiskGiB":5}`).StatusCode)
	require.Equal(t, http.StatusNotFound, h.as(t, "admin", http.MethodGet, "/api/v1/clusters/c-zzzzzzzzzz/pod-settings", "").StatusCode)
	require.Equal(t, http.StatusForbidden, h.as(t, "op", http.MethodGet, path, "").StatusCode)
}

func TestEventsPodFilter(t *testing.T) {
	h := newPodHub(t)
	p := h.createPod(t, "op", h.podReq("train", "pytorch"))
	q := "/api/v1/events?podId=" + p.ID
	evs := decode[[]api.Event](t, h.as(t, "op", http.MethodGet, q, ""))
	require.Len(t, evs, 1)
	require.Equal(t, store.EventPodCreated, evs[0].Type)
	require.Equal(t, p.ID, evs[0].PodID, "api v0.10.0: events carry podId")
	require.Empty(t, evs[0].IP, "no IPs below admin")
	require.Empty(t, decode[[]api.Event](t, h.as(t, "viewer", http.MethodGet, q, "")), "not the owner")
	require.Len(t, decode[[]api.Event](t, h.as(t, "admin", http.MethodGet, q, "")), 1)
	for _, e := range decode[[]api.Event](t, h.as(t, "viewer", http.MethodGet, "/api/v1/events?clusterId="+h.cluster.ID, "")) {
		require.NotEqual(t, store.EventPodCreated, e.Type, "pod events stay out of cluster events below admin")
	}
}
