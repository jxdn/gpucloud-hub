package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/litellm"
)

// P1-0 (doc 10 §2, spec 13 §1.1): a user finds endpoints through the
// summary (id, name, model, phase, URL), calls them, and manages their own
// account, but sees no clusters, events, runtimes or full endpoints.
func TestUserRole(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)
	u := h.addUser(t, "end-user", api.RoleUser)
	tok := h.newToken(t, u.ID, "laptop")
	as := []string{"Authorization", "Bearer " + tok}

	// The endpoint list and detail: exactly the summary's five fields.
	resp := h.send(t, http.MethodGet, "/api/v1/inference?clusterId=c-zzzzzzzzzz", "", as...)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list []map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	require.Len(t, list, 1, "clusterId is no filter for users")
	want := map[string]any{
		"id": h.epID, "name": "tiny", "model": list[0]["model"], "phase": "Ready",
		"url": publicOrigin + "/ep/" + h.epID + "/v1",
	}
	require.Equal(t, want, list[0])
	require.NotEmpty(t, list[0]["model"])

	resp = h.send(t, http.MethodGet, "/api/v1/inference/"+h.epID, "", as...)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var one map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&one))
	require.Equal(t, want, one)

	resp = h.send(t, http.MethodGet, "/api/v1/inference/ep-zzzzzzzzzz", "", as...)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)

	// A viewer still gets the full endpoint.
	viewer := h.addUser(t, "a-viewer", api.RoleViewer)
	resp = h.send(t, http.MethodGet, "/api/v1/inference/"+h.epID, "", "Authorization", "Bearer "+h.newToken(t, viewer.ID, "v"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var full api.InferenceEndpoint
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&full))
	require.Equal(t, h.clusterID, full.ClusterID)
	require.Equal(t, "mock", full.Runtime)

	// No infrastructure.
	for _, p := range []string{
		"/api/v1/clusters", "/api/v1/clusters/" + h.clusterID, "/api/v1/events",
		"/api/v1/events?endpointId=" + h.epID, "/api/v1/runtimes",
	} {
		resp = h.send(t, http.MethodGet, p, "", as...)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, p)
		require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code, p)
	}
	resp = h.send(t, http.MethodPost, "/api/v1/inference", mockBody(h.clusterID, "mine"), as...)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = h.send(t, http.MethodDelete, "/api/v1/inference/"+h.epID, "", as...)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	// Their own account, the system status, and calling the endpoint.
	resp = h.send(t, http.MethodGet, "/api/v1/auth/me", "", as...)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var me api.User
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&me))
	require.Equal(t, api.RoleUser, me.Role)
	for _, p := range []string{"/api/v1/tokens", "/api/v1/system/status"} {
		resp = h.send(t, http.MethodGet, p, "", as...)
		require.Equal(t, http.StatusOK, resp.StatusCode, p)
	}
	resp = h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"second","expiresIn":"720h"}`, as...)
	require.Equal(t, http.StatusCreated, resp.StatusCode, readBody(t, resp))

	resp = h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions", `{"model":"tiny","messages":[]}`, as...)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = h.send(t, http.MethodGet, "/ep/"+h.epID+"/v1/models", "", "Cookie", h.newSession(t, u.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, "Try it with a session")
}

// A user's metered calls get their own LiteLLM user and key, and their usage
// is their own: another user's is 403.
func TestUserRoleMetered(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.setPhase(t, api.PhaseReady)
	u := h.addUser(t, "end-user", api.RoleUser)
	tok := h.newToken(t, u.ID, "laptop")
	as := []string{"Authorization", "Bearer " + tok}

	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions",
		`{"messages":[{"role":"user","content":"Hello"}]}`, as...)
	require.Equal(t, http.StatusOK, resp.StatusCode, readBody(t, resp))
	id := tokenIDOf(t, h.testHub, tok)
	require.True(t, h.litellm.hasAlias(id), "the user's token has its LiteLLM key")
	require.Equal(t, "Bearer "+litellm.DeriveKey([]byte(testKeySecret), u.ID, id), h.litellm.lastCall(t).Header.Get("Authorization"))
	h.litellm.mu.Lock()
	require.True(t, h.litellm.users[u.ID], "the LiteLLM user exists")
	h.litellm.mu.Unlock()

	resp = h.send(t, http.MethodGet, "/api/v1/usage", "", as...)
	require.Equal(t, http.StatusOK, resp.StatusCode, readBody(t, resp))
	require.Equal(t, u.ID, h.litellm.activityQuery["user_id"], "forced to the caller")
	resp = h.send(t, http.MethodGet, "/api/v1/usage?userId="+h.admin.ID, "", as...)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}
