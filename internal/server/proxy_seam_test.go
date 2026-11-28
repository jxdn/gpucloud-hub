package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// A client's Connection header naming the identity headers must not make
// the hub's reverse proxy drop the identity it sets: the agent would then
// answer 403 (it refuses requests without identity), and on a buggy agent
// the request could run as the agent's own ServiceAccount.
func TestK8sProxyConnectionCannotDropIdentity(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)
	viewer := h.addUser(t, "vera", api.RoleViewer)
	tok := h.newToken(t, viewer.ID, "kubectl")

	resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/pods", "",
		"Authorization", "Bearer "+tok,
		"Connection", "X-Hub-Identity-User, X-Hub-Identity-Group, Impersonate-User",
		"X-Hub-Identity-Group", "hub:admins")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := rec.last(t)
	require.Equal(t, []string{"hub:local:vera"}, got.Header.Values(api.HeaderIdentityUser))
	require.Equal(t, []string{"hub:viewers"}, got.Header.Values(api.HeaderIdentityGroup), "a viewer stays a viewer")
	require.Empty(t, got.Header.Get("Connection"))
}

// Encoded dot segments in an /ep path never reach the agent: once
// decoded and cleaned they would leave /svc/hub-workloads/inf-{name}/8000
// for another Service, or the agent's /k8s/ proxy.
func TestInferenceProxyEncodedTraversal(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)

	for _, p := range []string{
		"/v1/..%2F..%2F..%2F..%2Fk8s/api/v1/secrets",
		"/v1/%2e%2e/%2e%2e/%2e%2e/%2e%2e/k8s/api",
		"/%2E%2E/inf-other/8000/v1/models",
	} {
		resp := h.send(t, http.MethodGet, "/ep/"+h.epID+p, "", "Authorization", "Bearer "+h.adminToken)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, p)
	}
	require.Zero(t, model.count(), "nothing reached the model server")

	// An encoded slash that is not a dot segment is kept escaped all the way.
	resp := h.send(t, http.MethodGet, "/ep/"+h.epID+"/v1/models%2Fx?a=1", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "the fake model server has no such route")
	got := model.last(t)
	require.Equal(t, "/v1/models/x", got.Path)
	require.True(t, strings.EqualFold("/v1/models%2Fx", got.RawPath), got.RawPath)
	require.Equal(t, "a=1", got.Query)
}
