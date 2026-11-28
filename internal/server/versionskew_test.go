package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

const skewWarning = "hub and agent gpucloud-api minor versions differ"

// TestAgentStatusVersionSkew (doc 11 §5): a status report from an agent built
// with another gpucloud-api minor version is still accepted, logs a warning
// and records cluster.version_skew once per change, visible below admin.
func TestAgentStatusVersionSkew(t *testing.T) {
	h := newTestHub(t)
	h.srv.apiVersion = "v0.6.0"
	c := h.createCluster(t, "edge-1")
	post := func(apiVersion string) {
		t.Helper()
		hdr := agentHeaders(c.Cluster.ID, c.Token)
		if apiVersion != "" {
			hdr = append(hdr, tunnel.HeaderAPIVersion, apiVersion)
		}
		st := api.AgentStatus{AgentVersion: "v0.5.0", Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{}}
		resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), hdr...)
		require.Equal(t, http.StatusNoContent, resp.StatusCode, "a skew never refuses the agent")
	}

	post("") // an agent older than gpucloud-api v0.6.0 sends no version
	post("v0.6.4")
	require.Empty(t, h.events(t, store.EventClusterVersionSkew))
	require.NotContains(t, h.logs.String(), skewWarning)

	post("v0.5.0")
	post("v0.5.0") // the next 15 s report
	evs := h.events(t, store.EventClusterVersionSkew)
	require.Len(t, evs, 1)
	require.Equal(t, store.AgentActor(c.Cluster.ID), evs[0].Actor)
	require.Equal(t, "agent built with gpucloud-api v0.5.0, hub with v0.6.0: the minor versions must match; re-install the agent from the portal", evs[0].Message)
	require.Equal(t, 1, strings.Count(h.logs.String(), skewWarning), "warned once, not per report")

	post("v0.6.0")
	require.Contains(t, h.logs.String(), "no longer skewed")
	post("v0.5.0-" + strings.Repeat("x", api.MaxAgentVersionLen)) // too long: treated as unknown
	require.Len(t, h.events(t, store.EventClusterVersionSkew), 1)
	post("v0.5.0")
	require.Len(t, h.events(t, store.EventClusterVersionSkew), 2)

	// Viewers and operators see it: cluster.* is in the non-admin allowlist (doc 10 §14).
	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator} {
		u := h.addUser(t, string(role), role)
		resp := h.send(t, http.MethodGet, "/api/v1/events?type="+store.EventClusterVersionSkew, "",
			"Authorization", "Bearer "+h.newToken(t, u.ID, "cli"))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, decode[[]api.Event](t, resp), 2, role)
	}
	require.NotContains(t, h.logs.String(), c.Token, "the token is never logged")
}

// TestTunnelVersionSkew: the tunnel connect checks the version too; the agent
// stays connected and a reconnect with the same version adds no event.
func TestTunnelVersionSkew(t *testing.T) {
	h := newTestHub(t)
	h.srv.apiVersion = "v0.6.0"
	c := h.createCluster(t, "edge-1")
	id := c.Cluster.ID

	agent := startFakeAgentAPI(t, h, id, c.Token, "v0.4.1")
	h.waitStatus(t, id, api.ClusterConnected, 5*time.Second)
	require.Eventually(t, func() bool { return len(h.events(t, store.EventClusterVersionSkew)) == 1 },
		5*time.Second, 5*time.Millisecond)
	code, _ := h.agentGet(t, id, "/healthz")
	require.Equal(t, http.StatusOK, code, "the hub still uses the tunnel")
	require.Contains(t, h.logs.String(), skewWarning)

	agent.stop()
	h.waitStatus(t, id, api.ClusterDisconnected, 2*time.Second)
	startFakeAgentAPI(t, h, id, c.Token, "v0.4.1")
	h.waitStatus(t, id, api.ClusterConnected, 5*time.Second)
	require.Eventually(t, func() bool { return len(h.events(t, store.EventClusterConnected)) == 2 },
		5*time.Second, 5*time.Millisecond)
	code, _ = h.agentGet(t, id, "/healthz")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, h.events(t, store.EventClusterVersionSkew), 1, "same skew after a reconnect: no new event")
}

// TestVersionSkewUnknownHub: a hub built in the workspace doesn't know its
// gpucloud-api version and never warns.
func TestVersionSkewUnknownHub(t *testing.T) {
	h := newTestHub(t)
	h.srv.apiVersion = ""
	c := h.createCluster(t, "edge-1")
	st := api.AgentStatus{AgentVersion: "v0.5.0", Endpoints: []api.EndpointStatus{}, PresentEndpointIDs: []string{}}
	hdr := append(agentHeaders(c.Cluster.ID, c.Token), tunnel.HeaderAPIVersion, "v0.1.0")
	resp := h.send(t, http.MethodPost, "/agent/v1/status", statusJSON(t, st), hdr...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Empty(t, h.events(t, store.EventClusterVersionSkew))
}
