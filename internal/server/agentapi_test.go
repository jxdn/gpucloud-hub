package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/status"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// agentHeaders are the headers a real agent sends.
func agentHeaders(clusterID, token string) []string {
	return []string{"Authorization", "Bearer " + token, headerAgentClusterID, clusterID, "Content-Type", "application/json"}
}

func statusJSON(t *testing.T, st api.AgentStatus) string {
	t.Helper()
	b, err := json.Marshal(st)
	require.NoError(t, err)
	return string(b)
}

// TestAgentAuthMiddleware drives agentAuth directly: only the right token
// for the right cluster passes, and everything else is the same 401.
func TestAgentAuthMiddleware(t *testing.T) {
	h := newTestHub(t)
	c1 := h.createCluster(t, "edge-1")
	c2 := h.createCluster(t, "edge-2")

	var gotCluster string
	mw := h.srv.agentAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCluster = agentCluster(r.Context())
		w.WriteHeader(http.StatusTeapot)
	}))

	tests := []struct {
		name string
		hdr  []string
		want int
	}{
		{"right token and cluster", []string{"Authorization", "Bearer " + c1.Token, headerAgentClusterID, c1.Cluster.ID}, http.StatusTeapot},
		{"lowercase bearer scheme", []string{"Authorization", "bearer " + c1.Token, headerAgentClusterID, c1.Cluster.ID}, http.StatusTeapot},
		{"no headers", nil, http.StatusUnauthorized},
		{"missing token", []string{headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"empty bearer", []string{"Authorization", "Bearer ", headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"basic scheme", []string{"Authorization", "Basic " + c1.Token, headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"bare token", []string{"Authorization", c1.Token, headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"two authorization headers", []string{"Authorization", "Bearer " + c1.Token, "Authorization", "Bearer " + c1.Token, headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"wrong token", []string{"Authorization", "Bearer " + ids.NewToken(), headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"the hash instead of the token", []string{"Authorization", "Bearer " + ids.HashToken(c1.Token), headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
		{"missing cluster ID", []string{"Authorization", "Bearer " + c1.Token}, http.StatusUnauthorized},
		{"another cluster's ID", []string{"Authorization", "Bearer " + c1.Token, headerAgentClusterID, c2.Cluster.ID}, http.StatusUnauthorized},
		{"unknown cluster", []string{"Authorization", "Bearer " + c1.Token, headerAgentClusterID, ids.NewClusterID()}, http.StatusUnauthorized},
		{"malformed cluster ID", []string{"Authorization", "Bearer " + c1.Token, headerAgentClusterID, "edge-1"}, http.StatusUnauthorized},
		{"user API token", []string{"Authorization", "Bearer " + h.adminToken, headerAgentClusterID, c1.Cluster.ID}, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCluster = ""
			req := httptest.NewRequest(http.MethodPost, "/agent/v1/status", nil)
			for i := 0; i+1 < len(tt.hdr); i += 2 {
				req.Header.Add(tt.hdr[i], tt.hdr[i+1])
			}
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)
			require.Equal(t, tt.want, rec.Code)
			if tt.want == http.StatusTeapot {
				require.Equal(t, c1.Cluster.ID, gotCluster)
				return
			}
			require.Empty(t, gotCluster, "the handler must not run")
			var e api.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&e))
			require.Equal(t, api.CodeUnauthenticated, e.Code)
			require.Equal(t, agentAuthFailedMsg, e.Error, "every failure looks the same")
		})
	}
	require.NotContains(t, h.logs.String(), c1.Token, "the token is never logged")
}

// TestAgentStatusUpdatesFacts posts a real api.AgentStatus through the router
// and checks the store: facts and last_seen_at change, the status does not.
func TestAgentStatusUpdatesFacts(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	other := h.createCluster(t, "edge-2")
	before := time.Now().Add(-time.Second)

	st := api.AgentStatus{
		AgentVersion: "v0.3.0", KubernetesVersion: "v1.34.2", NodeCount: 3, GPUAllocatable: 8,
		Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{},
	}
	resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, "v0.3.0", got.AgentVersion)
	require.Equal(t, "v1.34.2", got.KubernetesVersion)
	require.Equal(t, 3, got.NodeCount)
	require.Equal(t, 8, got.GPUAllocatable)
	require.NotNil(t, got.LastSeenAt)
	require.True(t, got.LastSeenAt.After(before), "last_seen_at is now")
	require.Equal(t, api.ClusterPending, got.Status, "only the tunnel changes the status (spec 09 §9.1)")
	require.Empty(t, h.events(t, store.EventClusterConnected))

	// The other cluster is untouched.
	o, err := h.st.GetCluster(context.Background(), other.Cluster.ID)
	require.NoError(t, err)
	require.Nil(t, o.LastSeenAt)
	require.Zero(t, o.NodeCount)

	// Users see the facts through the API.
	resp = h.do(t, http.MethodGet, "/api/v1/clusters/"+c.Cluster.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	view := decode[api.Cluster](t, resp)
	require.Equal(t, 3, view.NodeCount)
	require.Equal(t, 8, view.GPUAllocatable)
	require.Equal(t, "v0.3.0", view.AgentVersion)
	require.NotNil(t, view.LastSeenAt)

	// A later report replaces the facts and moves last_seen_at forward.
	first := *got.LastSeenAt
	time.Sleep(2 * time.Millisecond)
	st.NodeCount, st.GPUAllocatable = 4, 0
	resp = h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	got, err = h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, 4, got.NodeCount)
	require.Zero(t, got.GPUAllocatable)
	require.True(t, got.LastSeenAt.After(first))

	require.NotContains(t, h.logs.String(), c.Token, "the token is never logged")
}

func TestAgentStatusApplyErrorEvent(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	post := func(applyErr string) {
		t.Helper()
		st := api.AgentStatus{AgentVersion: "v0.3.0", AppliedRevision: 1, ApplyError: applyErr, Endpoints: []api.EndpointStatus{}}
		resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), agentHeaders(c.Cluster.ID, c.Token)...)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
	}

	post("")
	require.Empty(t, h.events(t, store.EventClusterApplyError))

	post("deployments.apps \"inf-x\" is forbidden")
	evs := h.events(t, store.EventClusterApplyError)
	require.Len(t, evs, 1)
	require.Equal(t, c.Cluster.ID, evs[0].ClusterID)
	require.Equal(t, store.AgentActor(c.Cluster.ID), evs[0].Actor)
	require.Contains(t, evs[0].Message, "is forbidden")

	post("deployments.apps \"inf-x\" is forbidden") // unchanged: no new event
	require.Len(t, h.events(t, store.EventClusterApplyError), 1)

	post("") // cleared: no event
	require.Len(t, h.events(t, store.EventClusterApplyError), 1)
	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Empty(t, got.ApplyError)
	require.Equal(t, int64(1), got.AppliedRevision)

	// A very long error is stored cut, and the event quotes less of it.
	post(strings.Repeat("é", status.MaxApplyErrorBytes))
	got, err = h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Len(t, got.ApplyError, status.MaxApplyErrorBytes)
	evs = h.events(t, store.EventClusterApplyError)
	require.Len(t, evs, 2)
	require.LessOrEqual(t, len(evs[0].Message), len("apply failed: ")+status.MaxEventApplyError)
}

// TestAgentStatusIngestsEndpoints: the handler hands endpoint statuses and
// present IDs to status.Ingest (covered in detail there): phases move with
// events, and a pruned deleting endpoint disappears from the API.
func TestAgentStatusIngestsEndpoints(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c.Cluster.ID, api.ClusterConnected))
	live := h.createInference(t, mockBody(c.Cluster.ID, "live"))
	gone := h.createInference(t, mockBody(c.Cluster.ID, "gone"))
	require.Equal(t, http.StatusAccepted, h.do(t, http.MethodDelete, "/api/v1/inference/"+gone.ID, "").StatusCode)
	rev, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)

	st := api.AgentStatus{
		AppliedRevision:    rev,
		Endpoints:          []api.EndpointStatus{{ID: live.ID, Phase: api.PhaseReady, Replicas: 1, ReadyReplicas: 1}},
		PresentEndpointIDs: []string{live.ID},
	}
	resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	resp = h.do(t, http.MethodGet, "/api/v1/inference/"+live.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	view := decode[api.InferenceEndpoint](t, resp)
	require.Equal(t, api.PhaseReady, view.Phase)
	require.Equal(t, 1, view.ReadyReplicas)
	require.Equal(t, http.StatusNotFound, h.do(t, http.MethodGet, "/api/v1/inference/"+gone.ID, "").StatusCode)

	evs := h.events(t, store.EventEndpointPhaseChanged)
	require.Len(t, evs, 1)
	require.Equal(t, "Pending → Ready", evs[0].Message)
	require.Equal(t, store.AgentActor(c.Cluster.ID), evs[0].Actor)
	require.NotEmpty(t, evs[0].IP)
	evs = h.events(t, store.EventEndpointDeleted)
	require.Len(t, evs, 1)
	require.Equal(t, gone.ID, evs[0].EndpointID)

	// Viewers see these events (doc 10 §14: endpoint.* is not admin-only).
	viewer := h.addUser(t, "vera", api.RoleViewer)
	resp = h.get(t, "/api/v1/events?clusterId="+c.Cluster.ID, "Authorization", "Bearer "+h.newToken(t, viewer.ID, "cli"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	seen := map[string]bool{}
	for _, e := range decode[[]api.Event](t, resp) {
		seen[e.Type] = true
	}
	require.True(t, seen[store.EventEndpointPhaseChanged])
	require.True(t, seen[store.EventEndpointDeleted])
	require.Contains(t, h.logs.String(), "agent status ingested")
	require.NotContains(t, h.logs.String(), c.Token, "the token is never logged")
}

func TestAgentStatusRejectsBadReports(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	hdr := agentHeaders(c.Cluster.ID, c.Token)

	tests := []struct {
		name, body string
		status     int
		code, msg  string
	}{
		{"empty body", "", http.StatusBadRequest, codeBadRequest, "empty"},
		{"not JSON", "{", http.StatusBadRequest, codeBadRequest, "not valid JSON"},
		{"wrong type", `{"nodeCount":"3"}`, http.StatusBadRequest, codeBadRequest, "nodeCount"},
		{"negative nodes", `{"nodeCount":-1}`, http.StatusBadRequest, api.CodeValidation, "nodeCount"},
		{"negative gpus", `{"gpuAllocatable":-1}`, http.StatusBadRequest, api.CodeValidation, "gpuAllocatable"},
		{"huge gpus", `{"gpuAllocatable":1000001}`, http.StatusBadRequest, api.CodeValidation, "gpuAllocatable"},
		{"negative revision", `{"appliedRevision":-1}`, http.StatusBadRequest, api.CodeValidation, "appliedRevision"},
		{"long versions", `{"agentVersion":"` + strings.Repeat("v", 129) + `","kubernetesVersion":"` + strings.Repeat("v", 129) + `"}`,
			http.StatusBadRequest, api.CodeValidation, "agentVersion: at most 128 characters; kubernetesVersion"},
		{"too large", `{"applyError":"` + strings.Repeat("x", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, codeTooLarge, "at most"},
		{"bad endpoint id", `{"endpoints":[{"id":"inf-qwen","phase":"Ready"}]}`, http.StatusBadRequest, api.CodeValidation, "endpoints[0].id"},
		{"hub-only phase", `{"endpoints":[{"id":"ep-k3jax2m4pq","phase":"Deleting"}]}`, http.StatusBadRequest, api.CodeValidation, "endpoints[0].phase"},
		{"bad present id", `{"presentEndpointIds":["c-k3jax2m4pq"]}`, http.StatusBadRequest, api.CodeValidation, "presentEndpointIds[0]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.send(t, http.MethodPost, "/agent/v1/status", tt.body, hdr...)
			require.Equal(t, tt.status, resp.StatusCode)
			e := readAPIError(t, resp)
			require.Equal(t, tt.code, e.Code)
			require.Contains(t, e.Error, tt.msg)
		})
	}
	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Nil(t, got.LastSeenAt, "refused reports change nothing")
}

func TestAgentRoutesNeedAgentAuth(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")

	// Unknown paths and methods under /agent/v1 are 401 without agent auth,
	// so the agent API can't be mapped; with it they are the real 404/405.
	for _, tt := range []struct{ method, path string }{
		{http.MethodGet, "/agent/v1/status"},
		{http.MethodGet, "/agent/v1/nope"},
		{http.MethodPost, "/agent/v1/status"},
	} {
		resp := h.send(t, tt.method, tt.path, "{}")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, tt.method+" "+tt.path)
	}
	resp := h.send(t, http.MethodGet, "/agent/v1/status", "", agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	resp = h.send(t, http.MethodGet, "/agent/v1/nope", "", agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	// After the cluster is deleted its token stops working.
	resp = h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp = h.send(t, http.MethodPost, "/agent/v1/status", "{}", agentHeaders(c.Cluster.ID, c.Token)...)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

// A cluster deleted between agentAuth and the update gets 401, not 500.
func TestAgentStatusClusterDeletedMeanwhile(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	req := httptest.NewRequest(http.MethodPost, "/agent/v1/status", strings.NewReader("{}"))
	req = req.WithContext(context.WithValue(req.Context(), agentClusterKey, ids.NewClusterID()))
	rec := httptest.NewRecorder()
	h.srv.agentStatus(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Nil(t, got.LastSeenAt)
}
