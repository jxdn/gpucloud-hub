package proxy

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"testing"

	"github.com/stretchr/testify/require"
)

var testTarget = Target{EndpointID: "ep-7hd2kq9wzn", Namespace: "hub-workloads", Service: "inf-qwen-small", Port: 8000}

// Spec 09 §14: every /ep/ rewrite is tested, so the prefix is neither lost
// nor doubled and the query and escaping survive.
func TestRewritePaths(t *testing.T) {
	for _, tt := range []struct{ in, path, rawPath, query string }{
		{in: "/ep/ep-7hd2kq9wzn/v1/chat/completions", path: "/svc/hub-workloads/inf-qwen-small/8000/v1/chat/completions"},
		{in: "/ep/ep-7hd2kq9wzn/v1/models?limit=2&after=a%3Db", path: "/svc/hub-workloads/inf-qwen-small/8000/v1/models", query: "limit=2&after=a%3Db"},
		{in: "/ep/ep-7hd2kq9wzn/", path: "/svc/hub-workloads/inf-qwen-small/8000/"},
		{in: "/ep/ep-7hd2kq9wzn", path: "/svc/hub-workloads/inf-qwen-small/8000/"},
		{in: "/ep/ep-7hd2kq9wzn/v1/models/org%2Fmodel", path: "/svc/hub-workloads/inf-qwen-small/8000/v1/models/org/model",
			rawPath: "/svc/hub-workloads/inf-qwen-small/8000/v1/models/org%2Fmodel"},
		{in: "/ep/ep-7hd2kq9wzn/ep/ep-7hd2kq9wzn/x", path: "/svc/hub-workloads/inf-qwen-small/8000/ep/ep-7hd2kq9wzn/x"},
	} {
		in := httptest.NewRequest(http.MethodPost, "https://hub.example"+tt.in, nil)
		pr := &httputil.ProxyRequest{In: in, Out: in.Clone(in.Context())}
		testTarget.Rewrite(pr)
		require.Equal(t, "http", pr.Out.URL.Scheme, tt.in)
		require.Equal(t, "agent", pr.Out.URL.Host, tt.in)
		require.Empty(t, pr.Out.Host, tt.in)
		require.Equal(t, tt.path, pr.Out.URL.Path, tt.in)
		require.Equal(t, tt.rawPath, pr.Out.URL.RawPath, tt.in)
		require.Equal(t, tt.query, pr.Out.URL.RawQuery, tt.in)
	}
}

// Credentials and X-Hub-* headers never reach the model server; everything
// else (content type, accept, OpenAI headers) does.
func TestRewriteStripsCredentials(t *testing.T) {
	in := httptest.NewRequest(http.MethodPost, "https://hub.example/ep/ep-7hd2kq9wzn/v1/chat/completions", nil)
	in.Header.Set("Authorization", "Bearer hub_pat_secret")
	in.Header.Set("Cookie", "hub_session=secret")
	in.Header.Set("X-Hub-Identity-User", "hub:local:mallory")
	in.Header.Set("X-Hub-Identity-Group", "hub:admins")
	in.Header.Set("X-Hub-Cluster-ID", "c-1")
	in.Header["x-hub-raw"] = []string{"non-canonical"}
	in.Header["authorization"] = []string{"Bearer lower"}
	in.Header.Set("Content-Type", "application/json")
	in.Header.Set("Accept", "text/event-stream")
	in.Header.Set("OpenAI-Organization", "org-1")
	pr := &httputil.ProxyRequest{In: in, Out: in.Clone(in.Context())}
	testTarget.Rewrite(pr)

	require.Equal(t, http.Header{
		"Content-Type":        {"application/json"},
		"Accept":              {"text/event-stream"},
		"Openai-Organization": {"org-1"},
	}, pr.Out.Header)
	require.Equal(t, "Bearer hub_pat_secret", in.Header.Get("Authorization"), "the incoming request is untouched")
}

func TestHasDotSegment(t *testing.T) {
	for p, want := range map[string]bool{
		"/ep/x/v1/models":         false,
		"/ep/x/v1/..models":       false,
		"/ep/x/v1/.well-known/a":  false,
		"/ep/x/../../k8s/api":     true,
		"/ep/x/v1/./models":       true,
		"/ep/x/v1/..":             true,
		"/ep/x/.":                 true,
		"/ep/x/v1/models/a...b/c": false,
	} {
		require.Equal(t, want, HasDotSegment(p), p)
	}
}

// New streams (FlushInterval -1) through the given transport.
func TestNewStreams(t *testing.T) {
	tr := http.DefaultTransport
	called := false
	p := New(testTarget, tr, nil, func(http.ResponseWriter, *http.Request, error) { called = true })
	require.Equal(t, tr, p.Transport)
	require.EqualValues(t, -1, p.FlushInterval)
	require.NotNil(t, p.Rewrite)
	p.ErrorHandler(nil, nil, nil)
	require.True(t, called)
}

// proxyTo returns New's proxy for testTarget, sending to upstream instead of
// the tunnel.
func proxyTo(upstream *httptest.Server) *httputil.ReverseProxy {
	p := New(testTarget, http.DefaultTransport, nil, nil)
	rewrite := p.Rewrite
	p.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		pr.Out.URL.Host = upstream.Listener.Addr().String()
	}
	return p
}

// A model server must not set cookies on the hub's origin, nor run script
// there: every response is sandboxed and never sniffed, whatever the model
// server sent; its other headers and the body pass through.
func TestNewHardensResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", "hub_session=evil; Path=/")
		w.Header().Add("Set-Cookie", "other=1")
		w.Header().Add("Content-Security-Policy", "script-src 'unsafe-inline'")
		w.Header().Add("Content-Security-Policy", "default-src *")
		w.Header().Set("X-Content-Type-Options", "")
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("X-Model", "tiny")
		_, _ = w.Write([]byte("<script>alert(1)</script>"))
	}))
	defer upstream.Close()

	rec := httptest.NewRecorder()
	proxyTo(upstream).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ep/ep-7hd2kq9wzn/", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Header().Values("Set-Cookie"))
	require.Equal(t, []string{"sandbox"}, rec.Header().Values("Content-Security-Policy"))
	require.Equal(t, []string{"nosniff"}, rec.Header().Values("X-Content-Type-Options"))
	require.Equal(t, "tiny", rec.Header().Get("X-Model"))
	require.Equal(t, "text/html", rec.Header().Get("Content-Type"))
	require.Equal(t, "<script>alert(1)</script>", rec.Body.String())
}

// The hardening headers are part of a stream's header, sent with its first
// flush, and don't hold the stream back.
func TestNewHardensStreamingResponse(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: one\n\n"))
		_ = http.NewResponseController(w).Flush()
		<-release
		_, _ = w.Write([]byte("data: two\n\n"))
	}))
	defer upstream.Close()
	defer close(release)

	front := httptest.NewServer(proxyTo(upstream))
	defer front.Close()
	resp, err := front.Client().Get(front.URL + "/ep/ep-7hd2kq9wzn/v1/chat/completions")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	// The header arrived while the upstream is still blocked.
	require.Equal(t, "sandbox", resp.Header.Get("Content-Security-Policy"))
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: one\n", line)
}

// The upstream listener's targets cut /upstream/{id} instead of /ep/{id}.
func TestRewriteUpstreamPrefix(t *testing.T) {
	up := testTarget
	up.Prefix = UpstreamPrefix
	in := httptest.NewRequest(http.MethodPost, "/upstream/"+up.EndpointID+"/v1/chat/completions?x=1", nil)
	in.Header.Set("Authorization", "Bearer upstream-key")
	pr := &httputil.ProxyRequest{In: in, Out: in.Clone(in.Context())}
	up.Rewrite(pr)
	require.Equal(t, "/svc/hub-workloads/inf-qwen-small/8000/v1/chat/completions", pr.Out.URL.Path)
	require.Equal(t, "x=1", pr.Out.URL.RawQuery)
	require.Empty(t, pr.Out.Header.Get("Authorization"), "the upstream key never reaches the model server")
	require.Equal(t, "/", up.Rest("/ep/"+up.EndpointID+"/v1"), "the /ep prefix doesn't match an upstream target")
}
