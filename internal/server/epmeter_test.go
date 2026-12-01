package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/openai"
)

const (
	testMasterKey   = "sk-test-master"
	testKeySecret   = "test-key-secret-0123456789abcdef0123"
	testUpstreamKey = "test-upstream-key-0123456789abcdef01"
)

// fakeLiteLLM stands in for the LiteLLM proxy: enough of its admin API for
// the hub's sync, and the OpenAI routes, which, like LiteLLM, check the
// virtual key, find the deployment by "model", call its api_base (the hub's
// upstream listener) with its api_key and the served model name, and answer
// with "model" set to the model_name (the endpoint ID).
type fakeLiteLLM struct {
	mu       sync.Mutex
	keys     map[string]string // key -> alias
	users    map[string]bool
	models   []litellm.Model
	nextID   int
	calls    []recordedRequest // OpenAI calls from the hub, as received
	adminOps map[string]int
	srv      *httptest.Server

	activity      []litellm.Day // the answer of /user/daily/activity
	activityQuery map[string]string
}

func newFakeLiteLLM(t *testing.T) *fakeLiteLLM {
	f := &fakeLiteLLM{keys: map[string]string{}, users: map[string]bool{}, adminOps: map[string]int{}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLiteLLM) lastCall(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.calls, "nothing reached LiteLLM")
	return f.calls[len(f.calls)-1]
}

func (f *fakeLiteLLM) numCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeLiteLLM) forgetKeys() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = map[string]string{}
}

func (f *fakeLiteLLM) hasAlias(alias string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.keys {
		if a == alias {
			return true
		}
	}
	return false
}

func jsonTo(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeLiteLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		f.openAI(w, r, b)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adminOps[r.Method+" "+r.URL.Path]++
	if r.URL.Path == "/health/readiness" {
		jsonTo(w, http.StatusOK, map[string]string{"status": "healthy", "db": "connected"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testMasterKey {
		jsonTo(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "bad master key"}})
		return
	}
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	switch r.Method + " " + r.URL.Path {
	case "POST /user/new":
		id, _ := body["user_id"].(string)
		if f.users[id] {
			jsonTo(w, http.StatusConflict, map[string]any{"error": map[string]string{"message": "exists"}})
			return
		}
		f.users[id] = true
		jsonTo(w, http.StatusOK, body)
	case "POST /key/generate":
		var k litellm.Key
		_ = json.Unmarshal(b, &k)
		for key, alias := range f.keys {
			if key == k.Key || alias == k.Alias {
				jsonTo(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "Key already exists"}})
				return
			}
		}
		f.keys[k.Key] = k.Alias
		jsonTo(w, http.StatusOK, map[string]string{"key": k.Key})
	case "POST /key/delete":
		n := 0
		for _, a := range body["key_aliases"].([]any) {
			for key, alias := range f.keys {
				if alias == a {
					delete(f.keys, key)
					n++
				}
			}
		}
		if n == 0 {
			jsonTo(w, http.StatusNotFound, map[string]any{"error": map[string]string{"message": "none"}})
			return
		}
		jsonTo(w, http.StatusOK, map[string]int{"deleted": n})
	case "GET /v2/model/info":
		jsonTo(w, http.StatusOK, map[string]any{"data": f.models, "total_pages": 1})
	case "GET /user/daily/activity":
		f.activityQuery = map[string]string{}
		for k := range r.URL.Query() {
			f.activityQuery[k] = r.URL.Query().Get(k)
		}
		jsonTo(w, http.StatusOK, map[string]any{"results": f.activity, "metadata": map[string]any{"page": 1, "total_pages": 1}})
	case "POST /model/new":
		var m litellm.Model
		_ = json.Unmarshal(b, &m)
		f.nextID++
		m.Info.ID = "dep-" + string(rune('0'+f.nextID))
		f.models = append(f.models, m)
		jsonTo(w, http.StatusOK, map[string]string{"model_id": m.Info.ID})
	case "POST /model/delete":
		for i, m := range f.models {
			if m.Info.ID == body["id"] {
				f.models = append(f.models[:i], f.models[i+1:]...)
				break
			}
		}
		jsonTo(w, http.StatusOK, map[string]string{"message": "deleted"})
	default:
		jsonTo(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
	}
}

func (f *fakeLiteLLM) openAI(w http.ResponseWriter, r *http.Request, b []byte) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedRequest{r.Method, r.URL.Path, r.URL.RawPath, r.URL.RawQuery, r.Header.Clone(), string(b)})
	_, keyOK := f.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	models := f.models
	f.mu.Unlock()
	if !keyOK {
		jsonTo(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{
			"message": "Authentication Error, Invalid API key provided.", "type": "token_not_found_in_db", "param": "key", "code": "401"}})
		return
	}
	var req map[string]any
	if err := json.Unmarshal(b, &req); err != nil {
		jsonTo(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "bad json"}})
		return
	}
	var dep *litellm.Model
	for i := range models {
		if models[i].Name == req["model"] {
			dep = &models[i]
		}
	}
	if dep == nil {
		jsonTo(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"message": "Invalid model name"}})
		return
	}
	modelName := dep.Name
	req["model"] = strings.TrimPrefix(dep.Params.Model, "openai/")
	ub, _ := json.Marshal(req)
	up, _ := http.NewRequestWithContext(r.Context(), http.MethodPost,
		dep.Params.APIBase+strings.TrimPrefix(r.URL.Path, "/v1"), bytes.NewReader(ub))
	up.Header.Set("Authorization", "Bearer "+dep.Params.APIKey)
	up.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		jsonTo(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{"message": err.Error()}})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	w.Header().Set("X-Litellm-Model-Api-Base", dep.Params.APIBase)
	w.Header().Set("Llm_provider-Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		out["model"] = modelName
		jsonTo(w, http.StatusOK, out)
		return
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if d, ok := strings.CutPrefix(line, "data: "); ok && d != "[DONE]" {
			var ev map[string]any
			_ = json.Unmarshal([]byte(d), &ev)
			ev["model"] = modelName
			eb, _ := json.Marshal(ev)
			line = "data: " + string(eb)
		}
		_, _ = io.WriteString(w, line+"\n")
		if line == "" {
			_ = http.NewResponseController(w).Flush()
		}
	}
}

// meteredHub is an epHub with the LiteLLM add-on on, talking to a fake
// LiteLLM, whose calls come back through an upstream listener.
type meteredHub struct {
	epHub
	litellm  *fakeLiteLLM
	upstream *httptest.Server
}

func newMeteredHub(t *testing.T, model http.Handler) meteredHub {
	t.Helper()
	fl := newFakeLiteLLM(t)
	var srv *Server
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.UpstreamHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(upstream.Close)

	h := newEPHub(t, model)
	srv = h.srv
	cfg := &srv.cfg
	cfg.LiteLLMURL, cfg.LiteLLMMasterKey = fl.srv.URL, testMasterKey
	cfg.LiteLLMKeySecret, cfg.UpstreamKey = testKeySecret, testUpstreamKey
	cfg.UpstreamURL = upstream.URL
	enableMeter(srv)
	return meteredHub{epHub: h, litellm: fl, upstream: upstream}
}

// enableMeter turns the add-on on in a test hub, as New does from cfg.
func enableMeter(s *Server) {
	s.meter = litellm.New(litellm.Options{
		Client:      litellm.NewClient(s.cfg.LiteLLMURL, s.cfg.LiteLLMMasterKey.Reveal(), nil),
		KeySecret:   []byte(s.cfg.LiteLLMKeySecret.Reveal()),
		UpstreamURL: s.cfg.UpstreamURL,
		UpstreamKey: s.cfg.UpstreamKey.Reveal(),
		Log:         s.log,
	})
	s.meterTransport = newLiteLLMTransport()
	s.upstream = s.newUpstreamHandler(s.log)
}

func TestMeteredPath(t *testing.T) {
	for in, want := range map[string]string{
		"/v1/chat/completions":   "/v1/chat/completions",
		"/v1/chat/completions/":  "/v1/chat/completions",
		"//v1//chat/completions": "/v1/chat/completions",
		"/chat/completions":      "/v1/chat/completions",
		"/v1/completions":        "/v1/completions",
		"/completions":           "/v1/completions",
		"/v1/embeddings":         "/v1/embeddings",
		"/embeddings":            "/v1/embeddings",
	} {
		got, ok := meteredPath(http.MethodPost, in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"/v1/models", "/", "/v1/chat", "/completion", "/health", "/v1/chat/completions/x"} {
		_, ok := meteredPath(http.MethodPost, in)
		require.False(t, ok, in)
	}
	_, ok := meteredPath(http.MethodGet, "/v1/chat/completions")
	require.False(t, ok, "only POST is metered")
}

func TestMeterCaller(t *testing.T) {
	tok := meterCaller(&auth.Principal{UserID: "u-aaaaaaaaaa", Username: "alice", ProviderID: "local",
		AuthMethod: auth.MethodToken, TokenID: "t-aaaaaaaaaa"})
	require.Equal(t, litellm.Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice", TokenID: "t-aaaaaaaaaa"}, tok)
	sess := meterCaller(&auth.Principal{UserID: "u-aaaaaaaaaa", Username: "alice", ProviderID: "local",
		AuthMethod: auth.MethodSession, SessionIDHash: "x"})
	require.Equal(t, "portal:u-aaaaaaaaaa", sess.Alias())
}

// Spec 12 §3.4: a metered call goes to LiteLLM with the derived key and
// "model" set to the endpoint ID, every other field kept byte for byte, no
// caller credentials, no Accept-Encoding; LiteLLM reaches the model server
// through the upstream listener; the answer says the served model name and
// carries none of LiteLLM's own headers.
func TestMeteredCallThroughLiteLLM(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)

	body := `{"model":"whatever", "messages":[{"role":"user","content":"Hello"}],"temperature":0.70,"seed":12345678901234567890}`
	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions?x=1", body,
		"Authorization", "Bearer "+h.adminToken, "Content-Type", "application/json",
		"Accept-Encoding", "gzip", "Cookie", "hub_session=abc", "X-Hub-Identity-User", "mallory")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "sandbox", resp.Header.Get("Content-Security-Policy"))
	require.Empty(t, resp.Header.Get("X-Litellm-Model-Api-Base"), "LiteLLM's headers are dropped")
	require.Empty(t, resp.Header.Get("Llm_provider-Content-Type"))
	var cc struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cc))
	require.Equal(t, "tiny", cc.Model, "the served model name, not the endpoint ID")
	require.Equal(t, "Hello there", cc.Choices[0].Message.Content)

	got := h.litellm.lastCall(t)
	require.Equal(t, "/v1/chat/completions", got.Path)
	require.Equal(t, "x=1", got.Query)
	want, err := openai.SetModel([]byte(body), h.epID)
	require.NoError(t, err)
	require.Equal(t, string(want), got.Body)
	tok := tokenIDOf(t, h.testHub, h.adminToken)
	require.Equal(t, "Bearer "+litellm.DeriveKey([]byte(testKeySecret), h.admin.ID, tok), got.Header.Get("Authorization"))
	require.Empty(t, got.Header.Get("Cookie"))
	require.Empty(t, got.Header.Get("X-Hub-Identity-User"))
	require.Empty(t, got.Header.Get("Accept-Encoding"))
	require.True(t, h.litellm.hasAlias(tok), "the token's key is created on first use")

	up := model.last(t)
	require.Equal(t, "/v1/chat/completions", up.Path)
	require.Empty(t, up.Header.Get("Authorization"), "the upstream key never reaches the model server")
	require.Contains(t, up.Body, `"model":"tiny"`)

	// Unmetered paths still go straight through the tunnel.
	n := h.litellm.numCalls()
	resp = h.send(t, http.MethodGet, "/ep/"+h.epID+"/v1/models", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, n, h.litellm.numCalls())
	require.Equal(t, "/v1/models", model.last(t).Path)
}

// tokenIDOf returns the ID of an API token's secret.
func tokenIDOf(t *testing.T, h *testHub, secret string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	p, err := h.auth.AuthenticateRequest(req)
	require.NoError(t, err)
	return p.TokenID
}

// The existing streaming test, through LiteLLM's path: the first chunk
// arrives before the model finishes, with the served model name restored.
func TestMeteredCallStreams(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)

	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions",
		`{"model":"tiny","stream":true,"messages":[{"role":"user","content":"Hello"}]}`,
		"Authorization", "Bearer "+h.adminToken, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	require.Equal(t, "sandbox", resp.Header.Get("Content-Security-Policy"))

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
		require.Contains(t, e, `"model":"tiny"`)
	case <-time.After(3 * time.Second):
		t.Fatal("the first SSE chunk was buffered")
	}
	close(model.release)
	var rest []string
	for e := range events {
		rest = append(rest, e)
	}
	require.Len(t, rest, 2)
	require.Contains(t, rest[0], `"model":"tiny"`)
	require.Equal(t, "data: [DONE]", rest[1])
}

func TestMeteredCallBadBodies(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)
	auth := []string{"Authorization", "Bearer " + h.adminToken}

	big := `{"prompt":"` + strings.Repeat("x", openai.MaxRequestBody) + `"}`
	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/completions", big, auth...)
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	e := readOpenAIError(t, resp)
	require.Equal(t, codeTooLarge, e.Error.Code)
	require.Equal(t, "invalid_request_error", e.Error.Type)

	for _, b := range []string{`[1,2]`, `not json`, ``} {
		resp = h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/embeddings", b, auth...)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, b)
		require.Equal(t, "invalid_request_body", readOpenAIError(t, resp).Error.Code)
	}
	require.Zero(t, h.litellm.numCalls())
	require.Zero(t, model.count())
}

// Spec 12 §2: with LiteLLM down, metered calls get 503
// metering_unavailable and never bypass metering; other paths still work,
// and the endpoint checks still come first.
func TestMeteredCallLiteLLMDown(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)
	h.litellm.srv.Close()

	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions",
		`{"messages":[{"role":"user","content":"Hello"}]}`, "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	e := readOpenAIError(t, resp)
	require.Equal(t, api.CodeMeteringUnavailable, e.Error.Code)
	require.Equal(t, "server_error", e.Error.Type)
	require.Zero(t, model.count(), "not sent around LiteLLM")
	require.NotContains(t, h.logs.String(), h.adminToken)
	require.NotContains(t, h.logs.String(), "sk-hub-", "derived keys are never logged")
	require.NotContains(t, h.logs.String(), testMasterKey)

	resp = h.send(t, http.MethodGet, "/ep/"+h.epID+"/v1/models", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "unmetered paths don't need LiteLLM")

	h.setPhase(t, api.PhaseDeploying)
	resp = h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions", `{}`, "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeEndpointNotReady, readAPIError(t, resp).Code)
}

// LiteLLM lost the key (a reset database): the hub renews it and retries
// once. A key LiteLLM keeps refusing is a 503, not LiteLLM's 401.
func TestMeteredCallRenewsLostKey(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)
	call := func() *http.Response {
		return h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions",
			`{"messages":[{"role":"user","content":"Hello"}]}`, "Authorization", "Bearer "+h.adminToken)
	}
	resp := call()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	h.litellm.forgetKeys()
	resp = call()
	require.Equal(t, http.StatusOK, resp.StatusCode, readBody(t, resp))

	// LiteLLM refuses even the renewed key.
	h.srv.meterTransport = refuseAll{}
	resp = call()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeMeteringUnavailable, readOpenAIError(t, resp).Error.Code)
}

type refuseAll struct{}

func (refuseAll) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Authentication Error"}}`))}, nil
}

// answerWith is a transport to LiteLLM that gives one fixed answer and
// counts the calls.
type answerWith struct {
	status int
	ctype  string
	body   string
	calls  *int
}

func (a answerWith) RoundTrip(*http.Request) (*http.Response, error) {
	*a.calls++
	return &http.Response{StatusCode: a.status, Header: http.Header{"Content-Type": {a.ctype}},
		Body: io.NopCloser(strings.NewReader(a.body)), ContentLength: int64(len(a.body))}, nil
}

// capturedError is a LiteLLM error body captured from the pinned image,
// with the endpoint ID it named replaced by want.
func capturedError(t *testing.T, name, id, want string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "litellm", "testdata", "errors", name+".json"))
	require.NoError(t, err)
	return strings.ReplaceAll(strings.TrimSpace(string(b)), id, want)
}

// Spec 12 §3.4: LiteLLM's error answers keep their status and OpenAI shape,
// but their message loses LiteLLM's wording and the endpoint ID. LiteLLM's
// own 401 renews the key, and the upstream listener's 401 is a 503 (neither
// is the client's fault); the model server's 401 passes on. Bodies that
// aren't JSON pass through.
func TestMeteredCallCleansLiteLLMErrors(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.setPhase(t, api.PhaseReady)
	call := func(a answerWith, stream bool) *http.Response {
		h.srv.meterTransport = a
		body := `{"messages":[{"role":"user","content":"Hello"}]}`
		if stream {
			body = `{"stream":true,"messages":[{"role":"user","content":"Hello"}]}`
		}
		return h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions", body, "Authorization", "Bearer "+h.adminToken)
	}
	const jsonType = "application/json"

	for _, stream := range []bool{false, true} {
		n := 0
		resp := call(answerWith{400, jsonType, capturedError(t, "context-window", "ep-bbbbbbbbbb", h.epID), &n}, stream)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		b := readBody(t, resp)
		require.Equal(t, strconv.Itoa(len(b)), resp.Header.Get("Content-Length"))
		require.Equal(t, `{"error":{"code":"400","message":"This model's maximum context length is 2048 tokens. However, you requested 4000 tokens.","param":null,"type":"invalid_request_error"}}`, b)
	}

	n := 0
	resp := call(answerWith{503, jsonType, capturedError(t, "upstream-503", "ep-aaaaaaaaaa", h.epID), &n}, false)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	e := readOpenAIErrorAny(t, resp)
	require.Equal(t, `inference endpoint "tiny" is not ready: phase Deploying`, e["message"])
	require.Equal(t, "503", e["code"])

	n = 0
	resp = call(answerWith{401, jsonType, capturedError(t, "upstream-listener-401", "ep-uuuuuuuuuu", h.epID), &n}, false)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeMeteringUnavailable, readOpenAIErrorAny(t, resp)["code"])
	require.Equal(t, 1, n, "the upstream listener's 401 doesn't renew the key")

	n = 0
	modelAuth := strings.Replace(capturedError(t, "upstream-listener-401", "ep-uuuuuuuuuu", h.epID),
		"the upstream listener needs Authorization: REDACTED", "Incorrect API key provided", 1)
	resp = call(answerWith{401, jsonType, modelAuth, &n}, false)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	e = readOpenAIErrorAny(t, resp)
	require.Equal(t, "Incorrect API key provided", e["message"])
	require.Equal(t, "invalid_request_error", e["type"])
	require.Equal(t, 1, n, "the model server's 401 doesn't renew the key")

	n = 0
	resp = call(answerWith{429, jsonType, capturedError(t, "cooldown", "ep-kkkkkkkkkk", h.epID), &n}, false)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	e = readOpenAIErrorAny(t, resp)
	require.Equal(t, "rate_limit_error", e["type"])
	require.NotContains(t, e["message"], h.epID)

	n = 0
	resp = call(answerWith{502, "text/plain", "upstream connect error", &n}, false)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Equal(t, "upstream connect error", readBody(t, resp))
}

func readOpenAIErrorAny(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var e struct {
		Error map[string]any `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
	return e.Error
}

// Spec 12 §3.5: the upstream listener needs HUB_UPSTREAM_KEY; it then does
// the /ep checks and proxies through the tunnel. The main listener doesn't
// serve it.
func TestUpstreamListener(t *testing.T) {
	model := newFakeOpenAI()
	h := newMeteredHub(t, model)
	h.setPhase(t, api.PhaseReady)
	url := h.upstream.URL + "/upstream/" + h.epID + "/v1/models"
	get := func(u string, hdr ...string) *http.Response {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		require.NoError(t, err)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Add(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	for name, hdr := range map[string][]string{
		"missing":    nil,
		"wrong":      {"Authorization", "Bearer " + testUpstreamKey + "x"},
		"not bearer": {"Authorization", testUpstreamKey},
		"hub token":  {"Authorization", "Bearer " + h.adminToken},
		"twice":      {"Authorization", "Bearer " + testUpstreamKey, "Authorization", "Bearer " + testUpstreamKey},
	} {
		resp := get(url, hdr...)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
		require.Equal(t, "invalid_api_key", readOpenAIError(t, resp).Error.Code, name)
	}
	require.Zero(t, model.count())

	resp := get(url, "Authorization", "Bearer "+testUpstreamKey)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.last(t).Header.Get("Authorization"))

	resp = get(h.upstream.URL+"/upstream/ep-zzzzzzzzzz/v1/models", "Authorization", "Bearer "+testUpstreamKey)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp = get(h.upstream.URL+"/api/v1/clusters", "Authorization", "Bearer "+testUpstreamKey)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "only /upstream/ is served there")

	main := h.send(t, http.MethodGet, "/upstream/"+h.epID+"/v1/models", "", "Authorization", "Bearer "+testUpstreamKey)
	require.Equal(t, http.StatusNotFound, main.StatusCode, "not on the public listener")

	h.setPhase(t, api.PhaseFailed)
	resp = get(url, "Authorization", "Bearer "+testUpstreamKey)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestServeUpstream(t *testing.T) {
	h := newTestHub(t)
	ln := listenLocal(t)
	require.Error(t, h.srv.ServeUpstream(context.Background(), ln), "off without the add-on")

	h.srv.cfg.UpstreamKey = config.Secret(testUpstreamKey)
	h.srv.cfg.LiteLLMURL = "http://127.0.0.1:1"
	enableMeter(h.srv)
	ln = listenLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.srv.ServeUpstream(ctx, ln) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/upstream/ep-aaaaaaaaaa/v1/models")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	_ = resp.Body.Close()
	cancel()
	require.NoError(t, <-done)
}

func TestSystemStatus(t *testing.T) {
	h := newTestHub(t)
	resp := h.do(t, http.MethodGet, "/api/v1/system/status", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"litellm":{"enabled":false,"healthy":false},
		"pods":{"linksEnabled":false,"sshEnabled":false}}`, readBody(t, resp))

	m := newMeteredHub(t, newFakeOpenAI())
	viewer := m.addUser(t, "vera", api.RoleViewer)
	vtok := m.newToken(t, viewer.ID, "v")
	resp = m.send(t, http.MethodGet, "/api/v1/system/status", "", "Authorization", "Bearer "+vtok)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"litellm":{"enabled":true,"healthy":true},
		"pods":{"linksEnabled":false,"sshEnabled":false}}`, readBody(t, resp))

	m.litellm.srv.Close()
	resp = m.send(t, http.MethodGet, "/api/v1/system/status", "", "Authorization", "Bearer "+vtok)
	st := decode[api.SystemStatus](t, resp)
	require.True(t, st.LiteLLM.Enabled)
	require.False(t, st.LiteLLM.Healthy)
	require.Contains(t, st.LiteLLM.Message, api.CodeMeteringUnavailable)
}

// Spec 13 §10.5: pod capability flags, seen by every role.
func TestSystemStatusPods(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) {
		c.PodsListenAddr, c.PodsPublicURL = ":0", "https://hub.example:8444"
		c.PodToolsImage = "gpucloud-podtools:dev"
	})
	viewer := h.addUser(t, "vera", api.RoleViewer)
	vtok := h.newToken(t, viewer.ID, "v")
	resp := h.send(t, http.MethodGet, "/api/v1/system/status", "", "Authorization", "Bearer "+vtok)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	st := decode[api.SystemStatus](t, resp)
	require.Equal(t, api.PodsStatus{LinksEnabled: true, LinksBaseURL: "https://hub.example:8444", SSHEnabled: true}, st.Pods)
}

// Spec 12 §3.3: revoking a token deletes its LiteLLM key, best-effort.
func TestRevokeDeletesLiteLLMKey(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.setPhase(t, api.PhaseReady)
	secret := h.newToken(t, h.admin.ID, "to-revoke")
	id := tokenIDOf(t, h.testHub, secret)
	resp := h.send(t, http.MethodPost, "/ep/"+h.epID+"/v1/chat/completions", `{"messages":[]}`, "Authorization", "Bearer "+secret)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, h.litellm.hasAlias(id))

	resp = h.do(t, http.MethodDelete, "/api/v1/tokens/"+id, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	h.srv.background.Wait()
	require.False(t, h.litellm.hasAlias(id))

	// LiteLLM down: the revoke still succeeds.
	secret = h.newToken(t, h.admin.ID, "to-revoke-2")
	h.litellm.srv.Close()
	resp = h.do(t, http.MethodDelete, "/api/v1/tokens/"+tokenIDOf(t, h.testHub, secret), "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	h.srv.background.Wait()
}

// The reconciler lists the hub's endpoints: it adds the Ready one.
func TestRunLiteLLMReconciles(t *testing.T) {
	h := newMeteredHub(t, newFakeOpenAI())
	h.setPhase(t, api.PhaseReady)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.srv.RunLiteLLM(ctx); close(done) }()
	require.Eventually(t, func() bool {
		h.litellm.mu.Lock()
		defer h.litellm.mu.Unlock()
		return len(h.litellm.models) == 1 && h.litellm.models[0].Name == h.epID
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done

	off := newTestHub(t)
	off.srv.RunLiteLLM(context.Background()) // returns at once
}

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}
