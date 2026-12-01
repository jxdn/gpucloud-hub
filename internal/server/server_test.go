package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type testHub struct {
	srv    *Server
	st     *store.Store
	auth   *auth.Service
	hasher *auth.Hasher
	logs   *syncBuffer
	http   *httptest.Server
	client *http.Client // sends adminToken unless the request has its own credentials
	admin  store.User
	// adminToken is a bearer token for admin, so API tests needn't log in.
	adminToken string
}

// newTestHub starts a hub on a temp-dir store. opts can change the loaded config.
func newTestHub(t *testing.T, opts ...func(*config.Config)) *testHub {
	t.Helper()
	cfg, err := config.Load(func(k string) string {
		return map[string]string{"HUB_DATA_DIR": t.TempDir()}[k]
	}, false)
	require.NoError(t, err)
	for _, o := range opts {
		o(&cfg)
	}
	catalog, err := desired.NewCatalog(cfg.MockImage)
	require.NoError(t, err)
	catalog = catalog.WithPodLinks(cfg.PodsPublicURL)
	notifier := desired.NewNotifier()
	st, err := store.Open(context.Background(), cfg.DataDir, store.WithChangeNotifier(notifier.Notify))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	aopts := auth.OptionsFromConfig(cfg, log)
	aopts.FailDelay = func(context.Context) {}
	hasher := auth.NewHasher(auth.Params{MemoryKiB: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32})
	local := auth.NewLocal(st, hasher, log)
	svc, err := auth.NewService(st, aopts, local)
	require.NoError(t, err)

	h := &testHub{srv: New(cfg, log, st, svc, tunnel.NewRegistry(), catalog, notifier, nil), st: st, auth: svc, hasher: hasher, logs: logs}
	h.admin = h.addUser(t, "admin", api.RoleAdmin)
	h.adminToken = h.newToken(t, h.admin.ID, "test-admin")
	h.http = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.http.Close)
	h.client = &http.Client{Transport: bearerTransport{token: h.adminToken, base: http.DefaultTransport}}
	return h
}

// bearerTransport adds a bearer token to requests that carry no credentials.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" && r.Header.Get("Cookie") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(r)
}

// addUser creates a local user without a password.
func (h *testHub) addUser(t *testing.T, username string, role api.Role) store.User {
	t.Helper()
	u, err := h.st.CreateUser(context.Background(), store.NewUser{
		ID: ids.NewUserID(), ProviderID: api.ProviderLocal, Username: username, Role: role,
	})
	require.NoError(t, err)
	return u
}

// setPassword gives a user a password and the must-change flag.
func (h *testHub) setPassword(t *testing.T, userID, password string, mustChange bool) {
	t.Helper()
	hash, err := h.hasher.Hash(password)
	require.NoError(t, err)
	require.NoError(t, h.st.SetUserPassword(context.Background(), userID, hash, mustChange))
}

// newToken creates an API token for a user and returns its secret.
func (h *testHub) newToken(t *testing.T, userID, name string) string {
	t.Helper()
	// Straight to the store: no auth.token_created event to disturb tests
	// that count events.
	secret, prefix := auth.NewAPITokenSecret()
	_, err := h.st.CreateAPIToken(context.Background(), store.NewAPIToken{
		ID: ids.NewAPITokenID(), UserID: userID, Name: name, Prefix: prefix,
		TokenHash: auth.HashSecret(secret), TTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	return secret
}

// newSession creates a session for a user and returns the Cookie header value.
func (h *testHub) newSession(t *testing.T, userID string) string {
	t.Helper()
	id, err := h.auth.CreateSession(context.Background(), userID, auth.LoginMeta{IP: "192.0.2.1"})
	require.NoError(t, err)
	return auth.SessionCookieName + "=" + id
}

// addRoute mounts an extra handler for middleware tests.
func (h *testHub) addRoute(pattern string, fn http.HandlerFunc) {
	h.srv.handler.(*chi.Mux).Get(pattern, fn)
}

func (h *testHub) get(t *testing.T, path string, hdr ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.http.URL+path, nil)
	require.NoError(t, err)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := h.client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readAPIError(t *testing.T, resp *http.Response) api.APIError {
	t.Helper()
	require.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
	var e api.APIError
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
	return e
}

func TestHealthz(t *testing.T) {
	h := newTestHub(t)
	resp := h.get(t, "/healthz")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, "ok\n", string(body))
	require.NotContains(t, h.logs.String(), `"path":"/healthz"`, "healthz is not access-logged")
}

func TestReadyz(t *testing.T) {
	h := newTestHub(t)
	resp := h.get(t, "/readyz")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotContains(t, h.logs.String(), `"path":"/readyz"`, "a passing readyz is not logged")

	require.NoError(t, h.st.Close())
	resp = h.get(t, "/readyz")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, codeUnavailable, readAPIError(t, resp).Code)
	require.Contains(t, h.logs.String(), `"path":"/readyz"`, "a failing readyz is logged")
}

func TestUnknownPathsAreJSON404(t *testing.T) {
	h := newTestHub(t)
	for _, p := range []string{"/api/v1/x", "/api/v1/clusters/anything", "/", "/clusters/anything", "/index.html"} {
		resp := h.get(t, p)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, p)
		require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code, p)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := newTestHub(t)
	resp, err := http.Post(h.http.URL+"/healthz", "text/plain", nil)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	require.Equal(t, codeMethodNotAllowed, readAPIError(t, resp).Code)
}

func TestRequestID(t *testing.T) {
	h := newTestHub(t)
	var seen string
	h.addRoute("/echo", func(w http.ResponseWriter, r *http.Request) { seen = RequestID(r.Context()) })

	resp := h.get(t, "/echo")
	id := resp.Header.Get(RequestIDHeader)
	require.Len(t, id, 16)
	require.Equal(t, id, seen, "handlers see the same ID")

	resp = h.get(t, "/echo", RequestIDHeader, "gw-123.abc")
	require.Equal(t, "gw-123.abc", resp.Header.Get(RequestIDHeader), "a well-formed incoming ID is kept")

	resp = h.get(t, "/echo", RequestIDHeader, "bad id\" injected")
	require.NotEqual(t, "bad id\" injected", resp.Header.Get(RequestIDHeader), "unsafe IDs are replaced")
	require.Len(t, resp.Header.Get(RequestIDHeader), 16)
}

func TestAccessLogNeverLogsQueryStrings(t *testing.T) {
	h := newTestHub(t)
	resp := h.get(t, "/api/v1/clusters/c-aaaaaaaaaa/install.yaml?token=supersecret")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	logs := h.logs.String()
	require.Contains(t, logs, `"path":"/api/v1/clusters/c-aaaaaaaaaa/install.yaml"`)
	require.Contains(t, logs, `"status":403`)
	require.Contains(t, logs, `"request_id":"`+resp.Header.Get(RequestIDHeader)+`"`)
	require.NotContains(t, logs, "supersecret")
}

func TestPanicBecomes500(t *testing.T) {
	h := newTestHub(t)
	h.addRoute("/boom", func(http.ResponseWriter, *http.Request) { panic("kaboom") })

	resp := h.get(t, "/boom")
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, codeInternal, e.Code)
	require.Contains(t, e.Error, resp.Header.Get(RequestIDHeader), "the message gives the request ID to quote")
	require.NotContains(t, e.Error, "kaboom", "panic details stay in the log")

	logs := h.logs.String()
	require.Contains(t, logs, "kaboom")
	require.Contains(t, logs, `"status":500`)

	// The server keeps serving.
	require.Equal(t, http.StatusOK, h.get(t, "/healthz").StatusCode)
}

func TestStreamingAndHijackPassThroughMiddleware(t *testing.T) {
	h := newTestHub(t)
	h.addRoute("/stream", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("first\n"))
		require.NoError(t, http.NewResponseController(w).Flush())
		<-r.Context().Done()
	})
	h.addRoute("/upgrade", func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\nhello")
		_ = rw.Flush()
	})

	// Flush: the first line arrives while the handler is still running.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.http.URL+"/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "first\n", line)
	cancel()
	_ = resp.Body.Close()

	// Hijack: a raw upgrade works.
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.http.URL, "http://"))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte("GET /upgrade HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"))
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	got, _ := io.ReadAll(conn)
	require.True(t, strings.HasPrefix(string(got), "HTTP/1.1 101"), "got %q", got)
	require.True(t, strings.HasSuffix(string(got), "hello"))

	require.Eventually(t, func() bool { return strings.Contains(h.logs.String(), `"status":101`) },
		2*time.Second, 10*time.Millisecond, "upgrades are logged as 101")
}

func TestServeShutsDownOnCancel(t *testing.T) {
	h := newTestHub(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.srv.Serve(ctx, ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	_, err = http.Get("http://" + ln.Addr().String() + "/healthz")
	require.Error(t, err, "listener is closed")
}

func TestServeReturnsListenerErrors(t *testing.T) {
	h := newTestHub(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, ln.Close())
	require.Error(t, h.srv.Serve(context.Background(), ln))
}
