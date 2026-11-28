package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeOpenAI is a tiny OpenAI-compatible model server standing in for
// mockllm, vLLM or llama.cpp behind the agent's /svc/ proxy: /v1/models and
// /v1/chat/completions, with and without "stream": true. A stream sends its
// first chunk, then waits for release before finishing.
type fakeOpenAI struct {
	mu      sync.Mutex
	reqs    []recordedRequest
	release chan struct{}
}

func newFakeOpenAI() *fakeOpenAI { return &fakeOpenAI{release: make(chan struct{})} }

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedRequest{r.Method, r.URL.Path, r.URL.RawPath, r.URL.RawQuery, r.Header.Clone(), string(b)})
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"tiny","object":"model","owned_by":"test"}]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, `{"error":{"message":"bad json","type":"invalid_request_error"}}`, http.StatusBadRequest)
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"`+req.Model+
				`","choices":[{"index":0,"message":{"role":"assistant","content":"Hello there"},"finish_reason":"stop"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		chunk := func(content string) string {
			return `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"` + content + `"}}]}` + "\n\n"
		}
		_, _ = io.WriteString(w, chunk("Hel"))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-f.release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, chunk("lo"))
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"no such route","type":"invalid_request_error"}}`)
	}
}

func (f *fakeOpenAI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeOpenAI) last(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.reqs, "nothing reached the model server")
	return f.reqs[len(f.reqs)-1]
}

// agentSvc is the fake agent's /svc/ proxy for one Service: it serves model
// under /svc/hub-workloads/inf-{name}/8000 and 404s anything else, so a
// wrong rewrite fails the test.
func agentSvc(name string, model http.Handler) http.Handler {
	return http.StripPrefix("/svc/hub-workloads/inf-"+name+"/8000", model)
}

// epHub is a hub with the mock runtime, a connected cluster and an
// endpoint "tiny" on it whose model server is model.
type epHub struct {
	*testHub
	clusterID, epID string
}

func newEPHub(t *testing.T, model http.Handler) epHub {
	t.Helper()
	h := newTestHub(t, withMock)
	cid := h.connectedCluster(t, "edge-1", agentSvc("tiny", model))
	ep := h.createInference(t, mockBody(cid, "tiny"))
	return epHub{testHub: h, clusterID: cid, epID: ep.ID}
}

func (h epHub) setPhase(t *testing.T, phase api.EndpointPhase) {
	t.Helper()
	require.NoError(t, h.st.UpdateEndpointStatus(context.Background(), h.epID, store.EndpointStatusUpdate{Phase: phase, ReadyReplicas: 1}))
}

func readOpenAIError(t *testing.T, resp *http.Response) openAIError {
	t.Helper()
	require.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
	var e openAIError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
	return e
}

// T16 accept: non-stream calls through /ep/{id}/v1/... reach the model
// server's /v1/... with the query, body and OpenAI headers, but without the
// caller's credentials or any X-Hub-* header; the response passes through.
func TestInferenceProxyNonStream(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)
	base := "/ep/" + h.epID

	resp := h.send(t, http.MethodGet, base+"/v1/models?limit=5", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"object":"list","data":[{"id":"tiny","object":"model","owned_by":"test"}]}`, readBody(t, resp))
	got := model.last(t)
	require.Equal(t, "/v1/models", got.Path)
	require.Equal(t, "limit=5", got.Query)

	body := `{"model":"tiny","messages":[{"role":"user","content":"Hello"}]}`
	resp = h.send(t, http.MethodPost, base+"/v1/chat/completions", body,
		"Authorization", "Bearer "+h.adminToken,
		"Cookie", "hub_session=whatever; other=1",
		"X-Hub-Identity-User", "hub:local:mallory",
		"X-Hub-Identity-Group", "hub:admins",
		"X-Hub-Cluster-ID", h.clusterID,
		"Content-Type", "application/json",
		"OpenAI-Organization", "org-test")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"), "the model server's headers pass through")
	var cc struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cc))
	require.Equal(t, "chat.completion", cc.Object)
	require.Equal(t, "Hello there", cc.Choices[0].Message.Content)

	got = model.last(t)
	require.Equal(t, http.MethodPost, got.Method)
	require.Equal(t, "/v1/chat/completions", got.Path)
	require.Equal(t, body, got.Body)
	require.Equal(t, "application/json", got.Header.Get("Content-Type"))
	require.Equal(t, "org-test", got.Header.Get("OpenAI-Organization"))
	for k := range got.Header {
		require.NotEqual(t, "Authorization", k)
		require.NotEqual(t, "Cookie", k)
		require.False(t, strings.HasPrefix(k, "X-Hub-"), "client %s reached the model server", k)
	}

	// A model server error passes through unchanged too.
	resp = h.send(t, http.MethodGet, base+"/v1/nope", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.JSONEq(t, `{"error":{"message":"no such route","type":"invalid_request_error"}}`, readBody(t, resp))

	require.NotContains(t, h.logs.String(), h.adminToken, "the token is never logged")
	require.NotContains(t, h.logs.String(), "limit=5", "query strings are never logged")
}

// T16 accept and spec 09 §14: an SSE token stream is not buffered. The
// first chunk reaches the client while the model server is still
// generating (blocked on release).
func TestInferenceProxyStreams(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)

	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions",
		`{"model":"tiny","stream":true,"messages":[{"role":"user","content":"Hello"}]}`,
		"Authorization", "Bearer "+h.adminToken, "Content-Type", "application/json", "Accept", "text/event-stream")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	require.Equal(t, "sandbox", resp.Header.Get("Content-Security-Policy"), "hardened before the first flush")
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))

	events := make(chan string)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if l := sc.Text(); l != "" {
				events <- l
			}
		}
	}()
	select {
	case e := <-events:
		require.Contains(t, e, `"content":"Hel"`)
	case <-time.After(3 * time.Second):
		t.Fatal("the first SSE chunk was buffered")
	}
	close(model.release)
	var rest []string
	for e := range events {
		rest = append(rest, e)
	}
	require.Len(t, rest, 2)
	require.Contains(t, rest[0], `"content":"lo"`)
	require.Equal(t, "data: [DONE]", rest[1])
}

// A model server's page (llama.cpp's web UI, a swapped image) is served on
// the hub's origin to a visitor with a session cookie: through the tunnel,
// it comes back sandboxed, never sniffed and without its cookies.
func TestInferenceProxyHardensResponse(t *testing.T) {
	model := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.Header().Add("Set-Cookie", auth.SessionCookieName+"=evil; Path=/")
		_, _ = io.WriteString(w, "<script>fetch('/api/v1/users')</script>")
	})
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)
	viewer := h.addUser(t, "portal-user", api.RoleViewer)

	resp := h.send(t, http.MethodGet, "/ep/"+h.epID+"/", "", "Cookie", h.newSession(t, viewer.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"sandbox"}, resp.Header.Values("Content-Security-Policy"))
	require.Equal(t, []string{"nosniff"}, resp.Header.Values("X-Content-Type-Options"))
	require.Empty(t, resp.Header.Values("Set-Cookie"))
	require.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
	require.Equal(t, "<script>fetch('/api/v1/users')</script>", readBody(t, resp))
}

// T16 accept: unknown → 404, not Ready → 503 endpoint_not_ready with the
// phase, deleting → 404, Ready but no tunnel → 503 cluster_not_connected.
// None of them reaches the model server.
func TestInferenceProxyEndpointStates(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	auth := []string{"Authorization", "Bearer " + h.adminToken}
	path := "/ep/" + h.epID + "/v1/models"

	resp := h.send(t, http.MethodGet, "/ep/ep-zzzzzzzzzz/v1/models", "", auth...)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeNotFound, e.Code)
	require.Contains(t, e.Error, "ep-zzzzzzzzzz")

	for _, phase := range []api.EndpointPhase{api.PhasePending, api.PhaseDeploying, api.PhaseFailed} {
		if phase != api.PhasePending {
			h.setPhase(t, phase)
		}
		resp = h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions", `{"model":"tiny"}`, auth...)
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, phase)
		e = readAPIError(t, resp)
		require.Equal(t, api.CodeEndpointNotReady, e.Code, phase)
		require.Contains(t, e.Error, string(phase))
	}

	// Ready on a cluster without a tunnel.
	other := h.createCluster(t, "edge-2")
	ep2 := h.createInference(t, mockBody(other.Cluster.ID, "tiny"))
	require.NoError(t, h.st.UpdateEndpointStatus(context.Background(), ep2.ID, store.EndpointStatusUpdate{Phase: api.PhaseReady, ReadyReplicas: 1}))
	resp = h.send(t, http.MethodGet, "/ep/"+ep2.ID+"/v1/models", "", auth...)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeClusterNotConnected, readAPIError(t, resp).Code)

	h.setPhase(t, api.PhaseReady)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, path, "", auth...).StatusCode)
	n := model.count()

	resp = h.do(t, http.MethodDelete, "/api/v1/inference/"+h.epID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp = h.send(t, http.MethodGet, path, "", auth...)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "deleting endpoints are gone from the proxy")
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)
	require.Equal(t, n, model.count(), "only the Ready call reached the model server")
}

// Doc 10 §8: a bearer API token or the session cookie, any role; anything
// else is a 401 in OpenAI format and reaches nothing. With the cookie,
// unsafe methods need our Origin (doc 10 §6); tokens are exempt.
func TestInferenceProxyAuth(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)
	models := "/ep/" + h.epID + "/v1/models"
	chat := "/ep/" + h.epID + "/v1/chat/completions"
	const body = `{"model":"tiny","messages":[]}`

	for name, hdr := range map[string][]string{
		"no credentials":      nil,
		"bad token":           {"Authorization", "Bearer hub_pat_" + strings.Repeat("A", 40)},
		"junk bearer":         {"Authorization", "Bearer junk"},
		"basic auth":          {"Authorization", "Basic YWRtaW46eA=="},
		"empty Authorization": {"Authorization", ""},
		"cluster agent token": {"Authorization", "Bearer " + h.createCluster(t, "edge-x").Token},
		"unknown session":     {"Cookie", auth.SessionCookieName + "=" + auth.NewSessionID()},
	} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			resp := h.send(t, m, models, body, hdr...)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s", name, m)
			oe := readOpenAIError(t, resp)
			require.Equal(t, "invalid_request_error", oe.Error.Type, name)
			require.Equal(t, "invalid_api_key", oe.Error.Code, name)
			require.Contains(t, oe.Error.Message, "API token", name)
		}
	}
	require.Zero(t, model.count(), "nothing reached the model server")

	// A stale cookie is cleared, like on the API.
	resp := h.send(t, http.MethodGet, models, "", "Cookie", auth.SessionCookieName+"="+auth.NewSessionID())
	require.NotNil(t, sessionCookie(resp))
	require.Equal(t, -1, sessionCookie(resp).MaxAge)

	// Every role may call endpoints, with a token or a session.
	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator, api.RoleAdmin} {
		u := h.addUser(t, "user-"+string(role), role)
		tok := h.newToken(t, u.ID, "sdk")
		resp := h.send(t, http.MethodPost, chat, body, "Authorization", "Bearer "+tok, "Content-Type", "application/json")
		require.Equal(t, http.StatusOK, resp.StatusCode, role)
		resp = h.send(t, http.MethodPost, chat, body, "Cookie", h.newSession(t, u.ID), "Origin", publicOrigin)
		require.Equal(t, http.StatusOK, resp.StatusCode, role)
	}

	// Cookie + CSRF: safe methods pass, unsafe ones need our Origin or
	// Sec-Fetch-Site: same-origin.
	viewer := h.addUser(t, "portal-user", api.RoleViewer)
	cookie := h.newSession(t, viewer.ID)
	n := model.count()
	for name, hdr := range map[string][]string{
		"no Origin":        nil,
		"foreign Origin":   {"Origin", "https://evil.example"},
		"null Origin":      {"Origin", "null"},
		"cross-site fetch": {"Sec-Fetch-Site", "cross-site"},
		"lookalike Origin": {"Origin", publicOrigin + ".evil.example"},
	} {
		resp := h.send(t, http.MethodPost, chat, body, append([]string{"Cookie", cookie}, hdr...)...)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, name)
		require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code, name)
	}
	require.Equal(t, n, model.count(), "refused cross-site calls reach nothing")
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, models, "", "Cookie", cookie, "Origin", "https://evil.example").StatusCode, "GET is safe")
	require.Equal(t, http.StatusOK, h.send(t, http.MethodPost, chat, body, "Cookie", cookie, "Origin", publicOrigin).StatusCode)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodPost, chat, body, "Cookie", cookie, "Sec-Fetch-Site", "same-origin").StatusCode)
	require.NotContains(t, model.last(t).Header, "Cookie", "the session never reaches the model server")

	// Tokens are exempt from the Origin rule: browsers never attach them.
	require.Equal(t, http.StatusOK, h.send(t, http.MethodPost, chat, body,
		"Authorization", "Bearer "+h.adminToken, "Origin", "https://evil.example").StatusCode)

	// The forced password change applies here too.
	must := h.addUser(t, "must-change", api.RoleOperator)
	h.setPassword(t, must.ID, testPassword(), true)
	resp = h.send(t, http.MethodPost, chat, body, "Authorization", "Bearer "+h.newToken(t, must.ID, "sdk"))
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code)

	logs := h.logs.String()
	require.NotContains(t, logs, h.adminToken)
	require.NotContains(t, logs, strings.TrimPrefix(cookie, auth.SessionCookieName+"="), "session IDs are never logged")
}

// A path with dot segments would leave the Service's prefix once the agent
// cleans it, so the hub refuses it.
func TestInferenceProxyDotSegments(t *testing.T) {
	model := newFakeOpenAI()
	h := newEPHub(t, model)
	h.setPhase(t, api.PhaseReady)
	for _, p := range []string{"/v1/../../../k8s/api", "/./v1/models", "/v1/%2e%2e/x"} {
		resp := h.send(t, http.MethodGet, "/ep/"+h.epID+p, "", "Authorization", "Bearer "+h.adminToken)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, p)
		require.Equal(t, codeBadRequest, readAPIError(t, resp).Code, p)
	}
	require.Zero(t, model.count())
}

// An agent that drops the request is a 502 in the hub's error format; the
// log names the endpoint but not the query string.
func TestInferenceProxyAgentError(t *testing.T) {
	h := newEPHub(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	h.setPhase(t, api.PhaseReady)
	resp := h.send(t, http.MethodGet, "/ep/"+h.epID+"/v1/models?secret-ish=q1w2e3", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, codeBadGateway, e.Code)
	require.Contains(t, e.Error, h.epID)
	logs := h.logs.String()
	require.Contains(t, logs, "inference proxy failed")
	require.NotContains(t, logs, "q1w2e3")
	require.NotContains(t, logs, h.adminToken)
}
