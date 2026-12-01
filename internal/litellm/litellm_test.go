package litellm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	testMaster      = "sk-master-test"
	testUpstreamKey = "upstream-key-0123456789abcdef0123456789"
	testUpstreamURL = "http://hub:8081"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

// fake is a fake LiteLLM admin API, enough for the hub's calls.
type fake struct {
	t  *testing.T
	mu sync.Mutex

	models []map[string]any // as LiteLLM returns them
	nextID int
	users  map[string]string // user ID -> alias
	keys   map[string]Key    // alias -> key

	calls       map[string]int // "METHOD /path" -> count
	neverLoaded bool           // answer the model list with LiteLLM's "not loaded" 500
	fail        map[string]int // "METHOD /path" -> status to answer instead
	ready       string         // readiness status; "" = healthy
	activity    [][]Day        // pages of /user/daily/activity
	lastQuery   map[string]string
}

func newFake(t *testing.T) (*fake, *Client) {
	f := &fake{t: t, users: map[string]string{}, keys: map[string]Key{}, calls: map[string]int{}, fail: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, NewClient(srv.URL+"/", testMaster, srv.Client())
}

func (f *fake) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

func writeJSONTo(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op := r.Method + " " + r.URL.Path
	f.calls[op]++
	if r.URL.Path == "/health/readiness" {
		st := f.ready
		if st == "" {
			st = "healthy"
		}
		writeJSONTo(w, http.StatusOK, map[string]string{"status": st, "db": "connected"})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testMaster {
		writeJSONTo(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"message": "Authentication Error"}})
		return
	}
	if st := f.fail[op]; st != 0 {
		writeJSONTo(w, st, map[string]any{"error": map[string]string{"message": "injected failure"}})
		return
	}
	var body map[string]any
	if r.Body != nil && r.Method == http.MethodPost {
		require.NoError(f.t, json.NewDecoder(r.Body).Decode(&body))
	}
	switch op {
	case "GET /v2/model/info":
		if f.neverLoaded {
			writeJSONTo(w, http.StatusInternalServerError, map[string]any{"error": map[string]string{
				"message": "{'error': 'LLM Model List not loaded in. Make sure you passed models in your config.yaml'}"}})
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		start, end := (page-1)*size, page*size
		start, end = min(start, len(f.models)), min(end, len(f.models))
		pages := (len(f.models) + size - 1) / size
		writeJSONTo(w, http.StatusOK, map[string]any{"data": f.models[start:end], "total_pages": pages, "current_page": page})
	case "POST /model/new":
		f.nextID++
		info, _ := body["model_info"].(map[string]any)
		if info == nil {
			info = map[string]any{}
		}
		info["id"] = fmt.Sprintf("dep-%d", f.nextID)
		params := body["litellm_params"].(map[string]any)
		delete(params, "api_key") // LiteLLM never returns it
		f.models = append(f.models, map[string]any{"model_name": body["model_name"], "litellm_params": params, "model_info": info})
		writeJSONTo(w, http.StatusOK, map[string]any{"model_id": info["id"]})
	case "POST /model/delete":
		for i, m := range f.models {
			if m["model_info"].(map[string]any)["id"] == body["id"] {
				f.models = append(f.models[:i], f.models[i+1:]...)
				writeJSONTo(w, http.StatusOK, map[string]string{"message": "deleted"})
				return
			}
		}
		writeJSONTo(w, http.StatusNotFound, map[string]any{"detail": map[string]string{"error": "model not found"}})
	case "POST /user/new":
		id := body["user_id"].(string)
		if _, ok := f.users[id]; ok {
			writeJSONTo(w, http.StatusConflict, map[string]any{"error": map[string]string{"message": "User already exists"}})
			return
		}
		f.users[id] = body["user_alias"].(string)
		writeJSONTo(w, http.StatusOK, map[string]any{"user_id": id})
	case "POST /key/generate":
		var k Key
		b, _ := json.Marshal(body)
		require.NoError(f.t, json.Unmarshal(b, &k))
		for _, old := range f.keys {
			if old.Alias == k.Alias || old.Key == k.Key {
				writeJSONTo(w, http.StatusBadRequest, map[string]any{"error": map[string]string{
					"message": "Unique key aliases across all keys are required. Key alias " + k.Alias + " already exists. " + k.Key}})
				return
			}
		}
		f.keys[k.Alias] = k
		writeJSONTo(w, http.StatusOK, map[string]any{"key": k.Key})
	case "POST /key/delete":
		n := 0
		for _, a := range body["key_aliases"].([]any) {
			if _, ok := f.keys[a.(string)]; ok {
				delete(f.keys, a.(string))
				n++
			}
		}
		if n == 0 {
			writeJSONTo(w, http.StatusNotFound, map[string]any{"error": map[string]string{"message": "no keys found"}})
			return
		}
		writeJSONTo(w, http.StatusOK, map[string]any{"deleted_keys": n})
	case "GET /user/daily/activity":
		f.lastQuery = map[string]string{}
		for k := range r.URL.Query() {
			f.lastQuery[k] = r.URL.Query().Get(k)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var res []Day
		if page-1 < len(f.activity) {
			res = f.activity[page-1]
		}
		writeJSONTo(w, http.StatusOK, map[string]any{"results": res, "metadata": map[string]any{
			"page": page, "total_pages": len(f.activity), "has_more": page < len(f.activity)}})
	default:
		writeJSONTo(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
	}
}

func newAddon(c *Client) *Addon {
	return New(Options{Client: c, KeySecret: testSecret, UpstreamURL: testUpstreamURL, UpstreamKey: testUpstreamKey,
		TokenName: func(_ context.Context, id string) string { return "name-of-" + id }})
}

// ---------- Keys ----------

func TestDeriveKey(t *testing.T) {
	k := DeriveKey(testSecret, "u-aaaaaaaaaa", "t-aaaaaaaaaa")
	require.True(t, strings.HasPrefix(k, KeyPrefix))
	require.Len(t, k, len(KeyPrefix)+43, "32 bytes of base64url without padding")
	require.Equal(t, k, DeriveKey(testSecret, "u-aaaaaaaaaa", "t-aaaaaaaaaa"), "stable")
	require.Equal(t, k, DeriveKey(testSecret, "u-bbbbbbbbbb", "t-aaaaaaaaaa"), "a token's key depends on the token only")

	others := []string{
		DeriveKey(testSecret, "u-aaaaaaaaaa", "t-bbbbbbbbbb"),
		DeriveKey(testSecret, "u-aaaaaaaaaa", ""),
		DeriveKey(testSecret, "u-bbbbbbbbbb", ""),
		DeriveKey([]byte("another secret, 32 bytes long!!!"), "u-aaaaaaaaaa", "t-aaaaaaaaaa"),
	}
	seen := map[string]bool{k: true}
	for _, o := range others {
		require.False(t, seen[o], "different per token, per user session and per secret")
		seen[o] = true
	}
	require.Equal(t, "portal:u-aaaaaaaaaa", Caller{UserID: "u-aaaaaaaaaa"}.Alias())
	require.Equal(t, "t-aaaaaaaaaa", Caller{UserID: "u-aaaaaaaaaa", TokenID: "t-aaaaaaaaaa"}.Alias())

	// LiteLLM's hash of a key: sha256 hex.
	require.Equal(t, "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", KeyHash("foo"))
}

func TestEnsureKey(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	ctx := context.Background()
	tok := Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice", TokenID: "t-aaaaaaaaaa"}

	key, err := a.EnsureKey(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, DeriveKey(testSecret, tok.UserID, tok.TokenID), key)
	require.Equal(t, "local:alice", f.users["u-aaaaaaaaaa"], "the user is created first, with its alias")
	got := f.keys["t-aaaaaaaaaa"]
	require.Equal(t, key, got.Key, "the caller-chosen key value")
	require.Equal(t, "u-aaaaaaaaaa", got.UserID)
	require.Equal(t, map[string]string{"hub_user_id": "u-aaaaaaaaaa", "hub_token_id": "t-aaaaaaaaaa",
		"hub_token_name": "name-of-t-aaaaaaaaaa"}, got.Metadata)

	// Known: no more calls.
	_, err = a.EnsureKey(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, 1, f.count("POST /key/generate"))
	require.Equal(t, 1, f.count("POST /user/new"))

	// The portal key of the same user: no second user, alias portal:<id>.
	_, err = a.EnsureKey(ctx, Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice"})
	require.NoError(t, err)
	require.Contains(t, f.keys, "portal:u-aaaaaaaaaa")
	require.NotContains(t, f.keys["portal:u-aaaaaaaaaa"].Metadata, "hub_token_id")
	require.Equal(t, 1, f.count("POST /user/new"))

	// After a hub restart (a new Addon) the user and key already exist: success.
	b := newAddon(c)
	key2, err := b.EnsureKey(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, key, key2)
}

func TestEnsureKeyConcurrentCallsCreateOnce(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, err := a.EnsureKey(context.Background(), Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice"})
			require.NoError(t, err)
		})
	}
	wg.Wait()
	require.Equal(t, 1, f.count("POST /key/generate"))
}

func TestEnsureKeyFailure(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	f.fail["POST /key/generate"] = http.StatusInternalServerError
	_, err := a.EnsureKey(context.Background(), Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice"})
	require.ErrorContains(t, err, "HTTP 500")
	delete(f.fail, "POST /key/generate")
	_, err = a.EnsureKey(context.Background(), Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice"})
	require.NoError(t, err, "not remembered as existing after a failure")
}

func TestRenewKeyReplacesAKeyUnderTheAlias(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	tok := Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice", TokenID: "t-aaaaaaaaaa"}
	// Another HUB_LITELLM_KEY_SECRET left a key under the alias.
	old := New(Options{Client: c, KeySecret: []byte("the old secret, also 32 bytes!!!")})
	_, err := old.EnsureKey(ctx, tok)
	require.NoError(t, err)

	a := newAddon(c)
	key, err := a.EnsureKey(ctx, tok)
	require.NoError(t, err, "already exists counts as success")
	require.NotEqual(t, key, f.keys["t-aaaaaaaaaa"].Key, "so LiteLLM would refuse the key")

	key, err = a.RenewKey(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, key, f.keys["t-aaaaaaaaaa"].Key)
	require.Equal(t, 1, f.count("POST /key/delete"))
}

func TestDeleteTokenKey(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	ctx := context.Background()
	tok := Caller{UserID: "u-aaaaaaaaaa", UserAlias: "local:alice", TokenID: "t-aaaaaaaaaa"}
	_, err := a.EnsureKey(ctx, tok)
	require.NoError(t, err)
	a.DeleteTokenKey(ctx, "t-aaaaaaaaaa")
	require.NotContains(t, f.keys, "t-aaaaaaaaaa")
	a.DeleteTokenKey(ctx, "t-aaaaaaaaaa") // 404: fine
	_, err = a.EnsureKey(ctx, tok)
	require.NoError(t, err)
	require.Contains(t, f.keys, "t-aaaaaaaaaa", "forgotten, so a new key is created if needed")
}

// ---------- Models ----------

var (
	epReady    = Endpoint{ID: "ep-aaaaaaaaaa", ClusterID: "c-aaaaaaaaaa", Name: "tiny", Ready: true}
	epPending  = Endpoint{ID: "ep-bbbbbbbbbb", ClusterID: "c-aaaaaaaaaa", Name: "pending"}
	epDeleting = Endpoint{ID: "ep-cccccccccc", ClusterID: "c-aaaaaaaaaa", Name: "going", Ready: true, Deleting: true}
)

func (f *fake) modelOf(epID string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, m := range f.models {
		if m["model_name"] == epID {
			out = append(out, m)
		}
	}
	return out
}

func TestReconcileAddsAndDeletes(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	ctx := context.Background()
	f.models = append(f.models,
		map[string]any{"model_name": "admin-model", "litellm_params": map[string]any{"model": "openai/x"},
			"model_info": map[string]any{"id": "admin-1"}},
		map[string]any{"model_name": "ep-dddddddddd", "litellm_params": map[string]any{"model": "openai/gone"},
			"model_info": map[string]any{"id": "gone-1", "hub_endpoint_id": "ep-dddddddddd"}},
		map[string]any{"model_name": epDeleting.ID, "litellm_params": map[string]any{"model": "openai/going"},
			"model_info": map[string]any{"id": "going-1", "hub_endpoint_id": epDeleting.ID}},
	)

	res, err := a.Reconcile(ctx, []Endpoint{epReady, epPending, epDeleting})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Added: 1, Deleted: 2}, res)

	ms := f.modelOf(epReady.ID)
	require.Len(t, ms, 1)
	p := ms[0]["litellm_params"].(map[string]any)
	require.Equal(t, "openai/tiny", p["model"])
	require.Equal(t, "http://hub:8081/upstream/ep-aaaaaaaaaa/v1", p["api_base"])
	require.Equal(t, 0.0, p["cooldown_time"], "cooldown off: one upstream 4xx must not 429 everyone")
	info := ms[0]["model_info"].(map[string]any)
	require.Equal(t, "c-aaaaaaaaaa", info["hub_cluster_id"])
	require.Equal(t, "tiny", info["hub_endpoint_name"])
	require.Empty(t, f.modelOf(epPending.ID), "not Ready: no model yet")
	require.Empty(t, f.modelOf(epDeleting.ID))
	require.Empty(t, f.modelOf("ep-dddddddddd"))
	require.Len(t, f.modelOf("admin-model"), 1, "models the hub didn't add are left alone")

	// Nothing to do the second time.
	res, err = a.Reconcile(ctx, []Endpoint{epReady, epPending})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{}, res)

	// Not Ready any more: the model stays (a restarting server doesn't churn it).
	notReady := epReady
	notReady.Ready = false
	res, err = a.Reconcile(ctx, []Endpoint{notReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{}, res)
}

// A deployment that drifted is replaced: here one without cooldown_time
// (as an older hub, or an admin edit, would leave it), so its fingerprint
// differs; also a renamed endpoint and duplicates.
func TestReconcileFixesDrift(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	ctx := context.Background()

	stale := a.model(epReady)
	stale.Params.CooldownTime = nil
	stale.Info.Sync = fingerprint(stale)
	require.NoError(t, c.AddModel(ctx, stale))
	require.NotContains(t, f.modelOf(epReady.ID)[0]["litellm_params"], "cooldown_time")

	res, err := a.Reconcile(ctx, []Endpoint{epReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Added: 1, Deleted: 1}, res)
	ms := f.modelOf(epReady.ID)
	require.Len(t, ms, 1)
	require.Equal(t, 0.0, ms[0]["litellm_params"].(map[string]any)["cooldown_time"])

	// A new HUB_UPSTREAM_KEY (never returned by LiteLLM) shows as drift too.
	b := New(Options{Client: c, KeySecret: testSecret, UpstreamURL: testUpstreamURL, UpstreamKey: "a-new-upstream-key-0123456789abcdef"})
	res, err = b.Reconcile(ctx, []Endpoint{epReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Added: 1, Deleted: 1}, res)

	// Duplicates: one stays.
	require.NoError(t, c.AddModel(ctx, b.model(epReady)))
	require.Len(t, f.modelOf(epReady.ID), 2)
	res, err = b.Reconcile(ctx, []Endpoint{epReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Deleted: 1}, res)
}

// A fresh LiteLLM that never had a model answers the list with a 500 "LLM
// Model List not loaded": that is an empty list. Other 500s are errors.
func TestReconcileModelListNotLoaded(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	f.neverLoaded = true
	res, err := a.Reconcile(context.Background(), []Endpoint{epReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Added: 1}, res)

	f.neverLoaded = false
	f.fail["GET /v2/model/info"] = http.StatusInternalServerError
	_, err = a.Reconcile(context.Background(), []Endpoint{epReady})
	require.ErrorContains(t, err, "HTTP 500: injected failure")
}

func TestReconcileReportsPartialFailures(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	f.fail["POST /model/new"] = http.StatusBadRequest
	res, err := a.Reconcile(context.Background(), []Endpoint{epReady})
	require.Error(t, err)
	require.Equal(t, ReconcileResult{}, res)
	delete(f.fail, "POST /model/new")
	res, err = a.Reconcile(context.Background(), []Endpoint{epReady})
	require.NoError(t, err)
	require.Equal(t, ReconcileResult{Added: 1}, res)
}

func TestEnsureModel(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	ctx := context.Background()
	require.NoError(t, a.EnsureModel(ctx, epReady))
	require.Len(t, f.modelOf(epReady.ID), 1)
	require.NoError(t, a.EnsureModel(ctx, epReady))
	require.Equal(t, 1, f.count("POST /model/new"))
	require.Equal(t, 1, f.count("GET /v2/model/info"), "known models cost nothing")

	// Known to the reconciler of another hub process: EnsureModel finds it.
	b := newAddon(c)
	require.NoError(t, b.EnsureModel(ctx, epReady))
	require.Equal(t, 1, f.count("POST /model/new"))

	// A renamed endpoint replaces the stale deployment.
	renamed := epReady
	renamed.Name = "tiny-2"
	require.NoError(t, b.EnsureModel(ctx, renamed))
	ms := f.modelOf(epReady.ID)
	require.Len(t, ms, 1)
	require.Equal(t, "openai/tiny-2", ms[0]["litellm_params"].(map[string]any)["model"])
}

func TestKickAndRun(t *testing.T) {
	f, c := newFake(t)
	a := newAddon(c)
	var nilAddon *Addon
	nilAddon.Kick() // nil-safe

	var mu sync.Mutex
	eps := []Endpoint{}
	list := func(context.Context) ([]Endpoint, error) {
		mu.Lock()
		defer mu.Unlock()
		return eps, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx, list); close(done) }()

	require.Eventually(t, func() bool { return f.count("GET /v2/model/info") >= 1 }, 5*time.Second, 10*time.Millisecond, "runs at start")
	mu.Lock()
	eps = []Endpoint{epReady}
	mu.Unlock()
	a.Kick()
	a.Kick() // coalesced, never blocks
	require.Eventually(t, func() bool { return len(f.modelOf(epReady.ID)) == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

// ---------- Health, activity, errors ----------

func TestReady(t *testing.T) {
	f, c := newFake(t)
	require.NoError(t, c.Ready(context.Background()))
	f.ready = "unhealthy"
	require.ErrorContains(t, c.Ready(context.Background()), "not ready")

	down := NewClient("http://127.0.0.1:1", testMaster, nil)
	require.Error(t, down.Ready(context.Background()))
}

func TestDailyActivityPages(t *testing.T) {
	f, c := newFake(t)
	f.activity = [][]Day{
		{{Date: "2026-11-28", Metrics: Metrics{APIRequests: 2}}},
		{{Date: "2026-11-29", Metrics: Metrics{APIRequests: 3}}},
	}
	from := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	days, err := c.DailyActivity(context.Background(), ActivityQuery{From: from, To: from.AddDate(0, 0, 1),
		UserID: "u-aaaaaaaaaa", Model: "openai/tiny"})
	require.NoError(t, err)
	require.Len(t, days, 2)
	require.Equal(t, int64(3), days[1].Metrics.APIRequests)
	require.Equal(t, 2, f.count("GET /user/daily/activity"))
	require.Equal(t, map[string]string{"start_date": "2026-11-28", "end_date": "2026-11-29", "page": "2",
		"page_size": "1000", "user_id": "u-aaaaaaaaaa", "model": "openai/tiny"}, f.lastQuery)

	var m Metrics
	m.Add(Metrics{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3, APIRequests: 4, SuccessfulRequests: 5, FailedRequests: 6})
	m.Add(m)
	require.Equal(t, Metrics{2, 4, 6, 8, 10, 12}, m)
}

func TestErrorMessages(t *testing.T) {
	require.Equal(t, "plain", errorMessage([]byte(`{"error":{"message":"plain"}}`)))
	require.Equal(t, "detail text", errorMessage([]byte(`{"detail":"detail text"}`)))
	require.Equal(t, "nested", errorMessage([]byte(`{"detail":{"error":"nested"}}`)))
	require.Equal(t, `{"x":1}`, errorMessage([]byte(`{"error":{"message":{"x":1}}}`)))
	require.Equal(t, "not json", errorMessage([]byte("not json")))
	require.Equal(t, "key sk-*** already exists", errorMessage([]byte(`{"error":{"message":"key sk-hub-abcdEFGH_123 already exists"}}`)),
		"keys never reach the logs")
	require.Len(t, errorMessage([]byte(strings.Repeat("a", 1000))), 303)
	require.Equal(t, "litellm GET /x: HTTP 502", (&Error{Op: "GET /x", Status: 502}).Error())

	_, c := newFake(t)
	bad := NewClient(c.BaseURL(), "wrong", nil)
	_, err := bad.ListModels(context.Background())
	require.ErrorContains(t, err, "HTTP 401")
}

// Spec 12 §8.3: an external endpoint's model calls its upstream directly,
// with its key or "none", and a changed key or URL is drift.
func TestExternalModel(t *testing.T) {
	a := newAddon(nil)
	e := Endpoint{ID: "ext-aaaaaaaaaa", Name: "llama", Ready: true, APIBase: "http://10.1.2.3:8000/v1", APIKey: "k1", Label: "lab-vllm"}
	m := a.model(e)
	if m.Name != e.ID || m.Params.Model != "openai/llama" || m.Params.APIBase != e.APIBase || m.Params.APIKey != "k1" ||
		m.Info.EndpointName != "lab-vllm" || m.Info.EndpointID != e.ID {
		t.Fatalf("model = %+v", m)
	}
	noKey := e
	noKey.APIKey = ""
	if got := a.model(noKey).Params.APIKey; got != ExternalNoKey {
		t.Errorf("api_key without a key = %q, want %q", got, ExternalNoKey)
	}
	if a.model(noKey).Info.Sync == m.Info.Sync {
		t.Error("a changed key must change the fingerprint")
	}
	moved := e
	moved.APIBase = "http://10.1.2.4:8000/v1"
	if a.model(moved).Info.Sync == m.Info.Sync {
		t.Error("a changed URL must change the fingerprint")
	}
}
