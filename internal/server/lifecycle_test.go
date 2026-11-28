package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Milestone C seam tests: the hub's side of the agent wire contract
// (spec 09 §9.2-§9.4), driven over HTTP the way gpucloud-agent's poller and
// reporter drive it, across agent restarts, hub restarts and an endpoint
// deleted and re-created under the same name.

// endpointIDLabels returns the hub.local/endpoint-id label of every object
// in st, keyed "Kind/name".
func endpointIDLabels(t *testing.T, st api.DesiredState) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, raw := range st.Objects {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
		require.NoError(t, json.Unmarshal(raw, &o))
		out[o.Kind+"/"+o.Metadata.Name] = o.Metadata.Labels["hub.local/endpoint-id"]
	}
	return out
}

// report posts an agent status report and expects 204.
func (h *testHub) report(t *testing.T, c api.CreateClusterResponse, st api.AgentStatus) {
	t.Helper()
	if st.Endpoints == nil {
		st.Endpoints = []api.EndpointStatus{}
	}
	if st.PresentEndpointIDs == nil {
		st.PresentEndpointIDs = []string{}
	}
	resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, readBody(t, resp))
}

// endpoint gets an endpoint through the API; ok is false on 404.
func (h *testHub) endpoint(t *testing.T, id string) (api.InferenceEndpoint, bool) {
	t.Helper()
	resp := h.do(t, http.MethodGet, "/api/v1/inference/"+id, "")
	if resp.StatusCode == http.StatusNotFound {
		return api.InferenceEndpoint{}, false
	}
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return decode[api.InferenceEndpoint](t, resp), true
}

// restart stops h's HTTP server and store and starts a new hub on the same
// data directory, as a hub process restart would. Tunnels and long-poll
// waiters do not survive; the admin token does (it is in the database).
func restart(t *testing.T, h *testHub) *testHub {
	t.Helper()
	h.http.Close()
	require.NoError(t, h.st.Close())

	cfg := h.srv.cfg
	catalog, err := desired.NewCatalog(cfg.MockImage)
	require.NoError(t, err)
	notifier := desired.NewNotifier()
	st, err := store.Open(context.Background(), cfg.DataDir, store.WithChangeNotifier(notifier.Notify))
	require.NoError(t, err, "reopening the store runs the migrations again")
	t.Cleanup(func() { _ = st.Close() })

	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	aopts := auth.OptionsFromConfig(cfg, log)
	aopts.FailDelay = func(context.Context) {}
	svc, err := auth.NewService(st, aopts, auth.NewLocal(st, h.hasher, log))
	require.NoError(t, err)

	n := &testHub{
		srv: New(cfg, log, st, svc, tunnel.NewRegistry(), catalog, notifier), st: st, auth: svc,
		hasher: h.hasher, logs: logs, admin: h.admin, adminToken: h.adminToken,
	}
	n.http = httptest.NewServer(n.srv.Handler())
	t.Cleanup(n.http.Close)
	n.client = &http.Client{Transport: bearerTransport{token: n.adminToken, base: http.DefaultTransport}}
	return n
}

func TestAgentWireLifecycle(t *testing.T) {
	h := newTestHub(t, withMock)
	h.srv.longPollTimeout = 50 * time.Millisecond
	c := h.createCluster(t, "edge-1")
	cid := c.Cluster.ID
	ctx := context.Background()
	// The tunnel sets Connected; without it a delete would hard-delete at once.
	require.NoError(t, h.st.SetClusterStatus(ctx, cid, api.ClusterConnected))

	// A fresh agent (lastApplied 0) gets the state at once, even when empty.
	p := h.poll(t, c, "0")
	require.Equal(t, http.StatusOK, p.status)
	require.Equal(t, desired.Namespace, p.state.Namespace)
	require.NotNil(t, p.state.Objects)
	require.Empty(t, p.state.Objects)
	rev1 := p.state.Revision
	require.Positive(t, rev1)

	// Nothing new: the poll is held, then 204.
	require.Equal(t, http.StatusNoContent, h.poll(t, c, strconv.FormatInt(rev1, 10)).status)

	// Create: the next poll carries the endpoint's objects, labelled with its ID.
	ep := h.createInference(t, mockBody(cid, "tiny"))
	p = h.poll(t, c, strconv.FormatInt(rev1, 10))
	require.Equal(t, http.StatusOK, p.status)
	rev2 := p.state.Revision
	require.Greater(t, rev2, rev1)
	require.Equal(t, map[string]string{"Deployment/inf-tiny": ep.ID, "Service/inf-tiny": ep.ID}, endpointIDLabels(t, p.state))

	// The agent applied rev2 and reports Deploying, then Ready.
	h.report(t, c, api.AgentStatus{AppliedRevision: rev2,
		Endpoints:          []api.EndpointStatus{{ID: ep.ID, Phase: api.PhaseDeploying, Replicas: 1, Message: "0/1 ready: pulling image"}},
		PresentEndpointIDs: []string{ep.ID}})
	got, _ := h.endpoint(t, ep.ID)
	require.Equal(t, api.PhaseDeploying, got.Phase)
	require.Equal(t, "0/1 ready: pulling image", got.Message)
	h.report(t, c, api.AgentStatus{AppliedRevision: rev2,
		Endpoints:          []api.EndpointStatus{{ID: ep.ID, Phase: api.PhaseReady, Replicas: 1, ReadyReplicas: 1}},
		PresentEndpointIDs: []string{ep.ID}})
	got, _ = h.endpoint(t, ep.ID)
	require.Equal(t, api.PhaseReady, got.Phase)
	require.Equal(t, 1, got.ReadyReplicas)

	// Agent restart: its first report has appliedRevision 0 and no endpoint
	// statuses (nothing applied yet). The hub keeps the endpoint as it was.
	h.report(t, c, api.AgentStatus{AppliedRevision: 0, PresentEndpointIDs: []string{ep.ID}})
	got, _ = h.endpoint(t, ep.ID)
	require.Equal(t, api.PhaseReady, got.Phase, "an agent restart must not reset the phase")
	// Its first poll (revision 0) gets the full state at once.
	p = h.poll(t, c, "0")
	require.Equal(t, http.StatusOK, p.status)
	require.Equal(t, rev2, p.state.Revision)
	require.Len(t, p.state.Objects, 2)

	// Delete: 202 Deleting; the next state no longer has the objects.
	resp := h.do(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Equal(t, api.PhaseDeleting, decode[api.InferenceEndpoint](t, resp).Phase)
	p = h.poll(t, c, strconv.FormatInt(rev2, 10))
	require.Equal(t, http.StatusOK, p.status)
	rev3 := p.state.Revision
	require.Greater(t, rev3, rev2)
	require.Empty(t, p.state.Objects)

	// While deleting, the name can't be reused.
	resp = h.do(t, http.MethodPost, "/api/v1/inference", mockBody(cid, "tiny"))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodeConflict, readAPIError(t, resp).Code)

	// A late report for rev2 (objects already gone) must not finish the
	// deletion: the agent hasn't applied the revision that removed them.
	h.report(t, c, api.AgentStatus{AppliedRevision: rev2})
	_, ok := h.endpoint(t, ep.ID)
	require.True(t, ok, "deleted before the agent applied the removing revision")
	// rev3 applied but the Deployment still listed (prune in progress).
	h.report(t, c, api.AgentStatus{AppliedRevision: rev3, PresentEndpointIDs: []string{ep.ID}})
	_, ok = h.endpoint(t, ep.ID)
	require.True(t, ok, "deleted while its Deployment is still present")
	// A stale status for the deleting endpoint doesn't change its phase.
	h.report(t, c, api.AgentStatus{AppliedRevision: rev2,
		Endpoints:          []api.EndpointStatus{{ID: ep.ID, Phase: api.PhaseReady, Replicas: 1, ReadyReplicas: 1}},
		PresentEndpointIDs: []string{ep.ID}})
	got, _ = h.endpoint(t, ep.ID)
	require.Equal(t, api.PhaseDeleting, got.Phase)
	// rev3 applied and gone: hard-deleted.
	h.report(t, c, api.AgentStatus{AppliedRevision: rev3})
	_, ok = h.endpoint(t, ep.ID)
	require.False(t, ok)
	require.Len(t, h.events(t, store.EventEndpointDeleted), 1)

	// Re-create under the same name: a new ID, and the objects carry it.
	ep2 := h.createInference(t, mockBody(cid, "tiny"))
	require.NotEqual(t, ep.ID, ep2.ID)
	p = h.poll(t, c, strconv.FormatInt(rev3, 10))
	require.Equal(t, http.StatusOK, p.status)
	rev4 := p.state.Revision
	require.Equal(t, map[string]string{"Deployment/inf-tiny": ep2.ID, "Service/inf-tiny": ep2.ID}, endpointIDLabels(t, p.state))
	// A status for the old ID (an agent that hasn't caught up) is ignored
	// and doesn't touch the new endpoint.
	h.report(t, c, api.AgentStatus{AppliedRevision: rev3,
		Endpoints: []api.EndpointStatus{{ID: ep.ID, Phase: api.PhaseFailed, Message: "ErrImagePull: x"}}})
	got, _ = h.endpoint(t, ep2.ID)
	require.Equal(t, api.PhasePending, got.Phase)

	// Hub restart: desired revision and endpoints persist; an agent that
	// already applied rev4 is held (204), one that is behind gets the state.
	h = restart(t, h)
	h.srv.longPollTimeout = 50 * time.Millisecond
	require.Equal(t, http.StatusNoContent, h.poll(t, c, strconv.FormatInt(rev4, 10)).status)
	p = h.poll(t, c, strconv.FormatInt(rev3, 10))
	require.Equal(t, http.StatusOK, p.status)
	require.Equal(t, rev4, p.state.Revision)
	got, ok = h.endpoint(t, ep2.ID)
	require.True(t, ok)
	require.Equal(t, ep2.Name, got.Name)

	// A database restored from an older copy is behind the agent: the agent
	// gets the hub's state at once instead of waiting for the hub to catch up.
	p = h.poll(t, c, strconv.FormatInt(rev4+10, 10))
	require.Equal(t, http.StatusOK, p.status)
	require.Equal(t, rev4, p.state.Revision)
}

// A long-poll that is waiting when its agent disconnects returns at once:
// it holds no goroutine or timer beyond the request.
func TestDesiredLongPollFreedOnDisconnect(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = time.Hour
	c := h.createCluster(t, "edge-1")
	rev, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)

	reqCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/agent/v1/desired?revision="+strconv.FormatInt(rev, 10), nil)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set(headerAgentClusterID, c.Cluster.ID)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.srv.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	h.waitForWaiter(t, c.Cluster.ID)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the long-poll kept running after its agent went away")
	}
}
