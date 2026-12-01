package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeResolver resolves names from a table; anything else fails.
func fakeResolver(table map[string]string) lookupIPFunc {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		if ip, ok := table[host]; ok {
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		}
		return nil, errors.New("no such host")
	}
}

// addExternal stores an external endpoint straight, skipping the SSRF
// guard, so it can point at a local fake upstream.
func addExternal(t *testing.T, h *testHub, id, name, upstream, apiKey string) store.ExternalEndpoint {
	t.Helper()
	e, err := h.st.CreateExternalEndpoint(context.Background(), store.ExternalEndpoint{
		ID: id, Name: name, UpstreamURL: upstream, Model: "upstream-llama", APIKey: apiKey,
	})
	require.NoError(t, err)
	return e
}

// Spec 12 §8.1, §8.5: admins create and delete; the key is never returned;
// the SSRF guard refuses internal hosts, names that resolve to them, and
// metadata addresses, and allows private ranges.
func TestExternalEndpointAPI(t *testing.T) {
	h := newTestHub(t)
	h.srv.cfg.LiteLLMURL = "http://litellm:4000"
	h.srv.lookupIP = fakeResolver(map[string]string{
		"vllm.lab": "10.1.2.3", "litellm": "172.18.0.3", "sneaky.lab": "172.18.0.3", "meta.lab": "169.254.169.254",
	})

	body := `{"name":"lab-vllm","displayName":"Lab vLLM","upstreamURL":"http://vllm.lab:8000/v1","model":"meta-llama/Llama-3.1-8B","apiKey":"upstream-secret"}`
	resp := h.do(t, http.MethodPost, "/api/v1/external-endpoints", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	raw := readBody(t, resp)
	require.NotContains(t, raw, "upstream-secret", "the key is write-only")
	var e api.ExternalEndpoint
	require.NoError(t, json.Unmarshal([]byte(raw), &e))
	require.True(t, strings.HasPrefix(e.ID, "ext-"))
	require.True(t, e.HasAPIKey)
	require.Equal(t, h.srv.cfg.PublicURL+"/ep/"+e.ID+"/v1", e.URL)
	require.Equal(t, api.ExternalHealthUnknown, e.Health)
	require.Len(t, h.events(t, store.EventExternalCreated), 1)

	resp = h.do(t, http.MethodPost, "/api/v1/external-endpoints", body)
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	for name, url := range map[string]string{
		"loopback":       "http://127.0.0.1:8000/v1",
		"metadata":       "http://169.254.169.254/latest",
		"compose name":   "http://litellm-db:5432",
		"litellm host":   "http://litellm:4000/v1",
		"resolves in":    "http://sneaky.lab/v1",
		"resolves meta":  "http://meta.lab/v1",
		"unresolvable":   "http://nowhere.lab/v1",
		"scheme":         "gopher://10.1.2.3/v1",
		"localhost name": "http://api.localhost/v1",
	} {
		b := `{"name":"x","upstreamURL":"` + url + `","model":"m"}`
		resp := h.do(t, http.MethodPost, "/api/v1/external-endpoints", b)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		require.Contains(t, readBody(t, resp), "upstreamURL", name)
	}
	resp = h.do(t, http.MethodPost, "/api/v1/external-endpoints", `{"name":"ok-ip","upstreamURL":"http://10.9.9.9:8000/v1","model":"m"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode, "a private IP is the use case")

	// Users see the summary only: no upstream URL.
	u := h.addUser(t, "alice", api.RoleUser)
	tok := h.newToken(t, u.ID, "alice")
	resp = h.send(t, http.MethodGet, "/api/v1/external-endpoints/"+e.ID, "", "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw = readBody(t, resp)
	require.NotContains(t, raw, "vllm.lab")
	require.Contains(t, raw, `"model":"meta-llama/Llama-3.1-8B"`)
	resp = h.send(t, http.MethodPost, "/api/v1/external-endpoints", body, "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	resp = h.do(t, http.MethodGet, "/api/v1/external-endpoints", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list []api.ExternalEndpoint
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	require.Len(t, list, 2)
	require.Equal(t, "http://vllm.lab:8000/v1", list[0].UpstreamURL, "admins see the upstream")

	resp = h.do(t, http.MethodDelete, "/api/v1/external-endpoints/"+e.ID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp = h.do(t, http.MethodDelete, "/api/v1/external-endpoints/"+e.ID, "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Len(t, h.events(t, store.EventExternalDeleted), 1)
}

// Spec 12 §8.2, §8.3: a call to an external endpoint goes through LiteLLM,
// which calls the upstream with the record's key; the answer names the
// upstream model; /v1/models is answered by the hub; other paths are 404.
func TestExternalEndpointCallThroughLiteLLM(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	upstream := newFakeOpenAI()
	us := httptest.NewServer(upstream)
	t.Cleanup(us.Close)
	ext := addExternal(t, h.testHub, "ext-aaaaaaaaaa", "lab-vllm", us.URL+"/v1", "upstream-secret")

	u := h.addUser(t, "bob", api.RoleUser)
	tok := h.newToken(t, u.ID, "bob")
	resp := h.send(t, http.MethodPost, "/ep/"+ext.ID+"/v1/chat/completions",
		`{"model":"anything","messages":[{"role":"user","content":"Hi"}]}`,
		"Authorization", "Bearer "+tok, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var cc struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cc))
	require.Equal(t, "upstream-llama", cc.Model)

	require.Contains(t, h.litellm.lastCall(t).Body, `"model":"`+ext.ID+`"`)
	got := upstream.last(t)
	require.Equal(t, "/v1/chat/completions", got.Path)
	require.Equal(t, "Bearer upstream-secret", got.Header.Get("Authorization"))
	require.Contains(t, got.Body, `"model":"upstream-llama"`)

	var dep litellm.Model
	h.litellm.mu.Lock()
	for _, m := range h.litellm.models {
		if m.Name == ext.ID {
			dep = m
		}
	}
	h.litellm.mu.Unlock()
	require.Equal(t, us.URL+"/v1", dep.Params.APIBase)
	require.Equal(t, "openai/upstream-llama", dep.Params.Model)
	require.Equal(t, "lab-vllm", dep.Info.EndpointName)

	resp = h.send(t, http.MethodGet, "/ep/"+ext.ID+"/v1/models", "", "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, readBody(t, resp), `"id":"upstream-llama"`)
	n := upstream.count()
	resp = h.send(t, http.MethodGet, "/ep/"+ext.ID+"/v1/files", "", "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, n, upstream.count(), "the hub never proxies to the upstream directly")

	resp = h.send(t, http.MethodPost, "/ep/ext-zzzzzzzzzz/v1/chat/completions", `{}`, "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = h.send(t, http.MethodPost, "/ep/"+ext.ID+"/v1/chat/completions", `{}`)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// The reconciler keeps the model and removes it once the record is gone.
	eps, err := h.srv.meterEndpoints(context.Background())
	require.NoError(t, err)
	_, err = h.srv.meter.Reconcile(context.Background(), eps)
	require.NoError(t, err)
	require.True(t, hasModel(h.litellm, ext.ID))
	require.NoError(t, h.st.DeleteExternalEndpoint(context.Background(), ext.ID))
	eps, err = h.srv.meterEndpoints(context.Background())
	require.NoError(t, err)
	_, err = h.srv.meter.Reconcile(context.Background(), eps)
	require.NoError(t, err)
	require.False(t, hasModel(h.litellm, ext.ID))
}

func hasModel(f *fakeLiteLLM, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.models {
		if m.Name == name {
			return true
		}
	}
	return false
}

// Spec 12 §8.2: with the add-on off, external calls are 503
// metering_unavailable, never unmetered.
func TestExternalEndpointNeedsMetering(t *testing.T) {
	h := newTestHub(t)
	upstream := newFakeOpenAI()
	us := httptest.NewServer(upstream)
	t.Cleanup(us.Close)
	ext := addExternal(t, h, "ext-aaaaaaaaaa", "lab-vllm", us.URL+"/v1", "")
	resp := h.send(t, http.MethodPost, "/ep/"+ext.ID+"/v1/chat/completions", `{"model":"x"}`, "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Contains(t, readBody(t, resp), api.CodeMeteringUnavailable)
	require.Zero(t, upstream.count())
}

// Spec 12 §8.4: the health check calls GET {upstream}/models with the key,
// follows no redirect, and its dialer refuses blocked addresses.
func TestExternalEndpointHealth(t *testing.T) {
	upstream := newFakeOpenAI()
	us := httptest.NewServer(upstream)
	t.Cleanup(us.Close)
	redirect := httptest.NewServer(http.RedirectHandler(us.URL+"/v1/models", http.StatusFound))
	t.Cleanup(redirect.Close)

	allowLoopback := func(ip netip.Addr) string {
		if ip.IsLoopback() {
			return ""
		}
		return api.BlockedUpstreamIP(ip)
	}
	h := newExternalHealth(allowLoopback)
	ctx := context.Background()
	exts := []store.ExternalEndpoint{
		{ID: "ext-aaaaaaaaaa", UpstreamURL: us.URL + "/v1/", APIKey: "k"},
		{ID: "ext-bbbbbbbbbb", UpstreamURL: us.URL + "/nope"},
		{ID: "ext-cccccccccc", UpstreamURL: redirect.URL + "/v1"},
	}
	h.checkAll(ctx, exts)
	require.Equal(t, api.ExternalHealthReachable, h.get("ext-aaaaaaaaaa").State)
	upstream.mu.Lock()
	var auths []string
	for _, r := range upstream.reqs {
		if r.Path == "/v1/models" {
			auths = append(auths, r.Header.Get("Authorization"))
		}
	}
	upstream.mu.Unlock()
	require.Equal(t, []string{"Bearer k"}, auths, "GET /v1/models with the key; the redirect is not followed")
	bad := h.get("ext-bbbbbbbbbb")
	require.Equal(t, api.ExternalHealthUnreachable, bad.State)
	require.Contains(t, bad.Message, "HTTP 404")
	require.NotNil(t, bad.CheckedAt)
	require.Equal(t, api.ExternalHealthUnreachable, h.get("ext-cccccccccc").State, "redirects are not followed")
	require.Equal(t, api.ExternalHealthUnknown, h.get("ext-dddddddddd").State)

	strict := newExternalHealth(api.BlockedUpstreamIP)
	st := strict.check(ctx, exts[0])
	require.Equal(t, api.ExternalHealthUnreachable, st.State)
	require.Contains(t, st.Message, "loopback", "the dialer re-checks the address")

	h.checkAll(ctx, exts[:1])
	require.Equal(t, api.ExternalHealthUnknown, h.get("ext-bbbbbbbbbb").State, "gone endpoints are dropped")
}

// RunExternalHealth checks at start, so the admin view shows the result.
func TestRunExternalHealth(t *testing.T) {
	h := newTestHub(t)
	us := httptest.NewServer(newFakeOpenAI())
	t.Cleanup(us.Close)
	h.srv.extHealth = newExternalHealth(func(netip.Addr) string { return "" })
	ext := addExternal(t, h, "ext-aaaaaaaaaa", "lab-vllm", us.URL+"/v1", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.srv.RunExternalHealth(ctx)
	require.Eventually(t, func() bool {
		return h.srv.externalView(ext).Health == api.ExternalHealthReachable
	}, 5*time.Second, 10*time.Millisecond)
}

// Spec 12 §8.3: usage names an external endpoint and its upstream model.
func TestUsageNamesExternal(t *testing.T) {
	h := newTestHub(t)
	addExternal(t, h, "ext-aaaaaaaaaa", "lab-vllm", "http://10.1.2.3/v1", "")
	names, err := h.srv.usageNames(context.Background())
	require.NoError(t, err)
	require.Equal(t, "upstream-llama", servedModel("ext-aaaaaaaaaa", names))
	require.Equal(t, "lab-vllm", names.external["ext-aaaaaaaaaa"].Name)
}
