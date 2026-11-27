package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
)

// Anonymous callers reach the public routes and nothing else (doc 10 §8).
// send (unlike get) adds no credentials.
func TestAnonymousRouteBoundary(t *testing.T) {
	h := newTestHub(t, withCA)
	c := h.createCluster(t, "edge-pub")

	public := []string{"/healthz", "/readyz", "/ca.pem", "/api/v1/clusters/" + c.Cluster.ID + "/install.yaml?token=" + c.Token}
	for _, p := range public {
		resp := h.send(t, http.MethodGet, p, "")
		require.Equal(t, http.StatusOK, resp.StatusCode, p)
	}
	// A wrong install token is the install route's 403, not the user API's 401.
	resp := h.send(t, http.MethodGet, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token=nope", "")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/clusters"},
		{http.MethodGet, "/api/v1/clusters/" + c.Cluster.ID},
		{http.MethodDelete, "/api/v1/clusters/" + c.Cluster.ID},
		{http.MethodPost, "/api/v1/clusters"},
		{http.MethodGet, "/api/v1/events"},
		{http.MethodGet, "/api/v1/system/ca"},
	} {
		resp := h.send(t, tc.method, tc.path, `{"name":"x"}`)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s", tc.method, tc.path)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeUnauthenticated, e.Code, "authenticate runs before CSRF: %s %s", tc.method, tc.path)
		require.Empty(t, resp.Cookies(), "no cookie sent, none cleared")
	}
	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err, "the anonymous DELETE did nothing")
	require.Equal(t, c.Cluster.ID, got.ID)
}

// A bad Authorization header never falls back to the cookie, and the
// (valid) cookie is not cleared because of it.
func TestMalformedAuthorizationKeepsCookie(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	for _, authz := range []string{"Bearer junk", "Bearer", "Token " + h.adminToken, "Bearer\t" + h.adminToken, "Bearer " + h.adminToken + "x"} {
		resp := h.send(t, http.MethodGet, "/api/v1/clusters", "", "Authorization", authz, "Cookie", cookie)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, authz)
		for _, c := range resp.Cookies() {
			require.NotEqual(t, auth.SessionCookieName, c.Name, "%q: a bad header must not log the browser out", authz)
		}
	}
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", cookie).StatusCode)
}

// The CSRF rule applies to every unsafe method, not just the ones the
// current routes use. Unit test on the middleware, since chi answers 405
// before group middleware for methods without a route.
func TestCSRFMethods(t *testing.T) {
	h := newTestHub(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mw := h.srv.csrf(next)
	sess := &auth.Principal{UserID: h.admin.ID, AuthMethod: auth.MethodSession}
	tok := &auth.Principal{UserID: h.admin.ID, AuthMethod: auth.MethodToken}
	call := func(p *auth.Principal, method string, hdr ...string) int {
		r := httptest.NewRequest(method, "/api/v1/x", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Add(hdr[i], hdr[i+1])
		}
		r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, r)
		return w.Code
	}
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		require.Equal(t, http.StatusTeapot, call(sess, m, "Origin", "https://evil.example"), m)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodConnect, http.MethodTrace, "PROPFIND", "post"} {
		require.Equal(t, http.StatusForbidden, call(sess, m, "Origin", "https://evil.example"), "%s cross-site", m)
		require.Equal(t, http.StatusForbidden, call(sess, m), "%s without Origin or Sec-Fetch-Site", m)
		require.Equal(t, http.StatusTeapot, call(sess, m, "Origin", publicOrigin), "%s same origin", m)
		require.Equal(t, http.StatusTeapot, call(tok, m, "Origin", "https://evil.example"), "%s bearer exempt", m)
	}
}

// Look-alike origins, ports, case, and Sec-Fetch-Site spellings.
func TestCSRFOriginEdges(t *testing.T) {
	h := newTestHub(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mw := h.srv.csrf(next)
	sess := &auth.Principal{UserID: h.admin.ID, AuthMethod: auth.MethodSession}
	call := func(hdr ...string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/clusters", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Add(hdr[i], hdr[i+1])
		}
		r = r.WithContext(auth.WithPrincipal(r.Context(), sess))
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, r)
		return w.Code
	}
	refused := map[string][]string{
		"userinfo trick":           {"Origin", "https://localhost:8443@evil.example"},
		"userinfo before host":     {"Origin", "https://evil@localhost:8443"},
		"path":                     {"Origin", "https://localhost:8443/x"},
		"query":                    {"Origin", "https://localhost:8443?x"},
		"fragment":                 {"Origin", "https://localhost:8443#x"},
		"trailing dot":             {"Origin", "https://localhost.:8443"},
		"suffix host":              {"Origin", "https://evillocalhost:8443"},
		"subdomain":                {"Origin", "https://a.localhost:8443"},
		"leading zero port":        {"Origin", "https://localhost:08443"},
		"default port":             {"Origin", "https://localhost"},
		"other scheme":             {"Origin", "wss://localhost:8443"},
		"no scheme":                {"Origin", "localhost:8443"},
		"surrounding space":        {"Origin", " https://localhost:8443"},
		"two origins":              {"Origin", publicOrigin + " https://evil.example"},
		"null":                     {"Origin", "null"},
		"Sec-Fetch-Site none":      {"Sec-Fetch-Site", "none"},
		"Sec-Fetch-Site uppercase": {"Sec-Fetch-Site", "Same-Origin"},
		"bad Origin + same-origin": {"Origin", "garbage", "Sec-Fetch-Site", "same-origin"},
	}
	for name, hdr := range refused {
		require.Equal(t, http.StatusForbidden, call(hdr...), name)
	}
	allowed := map[string][]string{
		"exact":            {"Origin", publicOrigin},
		"uppercase scheme": {"Origin", "HTTPS://LOCALHOST:8443"},
		"trailing slash":   {"Origin", publicOrigin + "/"},
	}
	for name, hdr := range allowed {
		require.Equal(t, http.StatusTeapot, call(hdr...), name)
	}
}

// IPv6 and default-port public URLs normalise the same way as browser origins.
func TestCSRFPublicURLForms(t *testing.T) {
	for _, tc := range []struct {
		publicURL, origin string
		want              int
	}{
		{"https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443", http.StatusTeapot},
		{"https://[2001:db8::1]:8443", "https://[2001:db8::2]:8443", http.StatusForbidden},
		{"https://[2001:DB8::1]", "https://[2001:db8::1]", http.StatusTeapot},
		{"https://Hub.Example.Test", "https://hub.example.test", http.StatusTeapot},
		{"https://hub.example.test", "https://hub.example.test:443", http.StatusTeapot},
		{"https://hub.example.test", "https://hub.example.test:8443", http.StatusForbidden},
	} {
		h := newTestHub(t, func(c *config.Config) { c.PublicURL = tc.publicURL })
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Origin", tc.origin)
		r = r.WithContext(auth.WithPrincipal(r.Context(), &auth.Principal{AuthMethod: auth.MethodSession}))
		w := httptest.NewRecorder()
		h.srv.csrf(next).ServeHTTP(w, r)
		require.Equal(t, tc.want, w.Code, "public %s, origin %s", tc.publicURL, tc.origin)
	}
}

// A WebSocket upgrade is recognised the way WebSocket servers recognise it
// (RFC 6455 §4.2.1: Upgrade is a token list, case-insensitive; coder/websocket
// checks every Upgrade value). The CSRF check must cover every form the
// shell's websocket.Accept would accept, or a GET upgrade slips past it.
func TestCSRFWebSocketUpgradeForms(t *testing.T) {
	h := newTestHub(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mw := h.srv.csrf(next)
	sess := &auth.Principal{UserID: h.admin.ID, AuthMethod: auth.MethodSession}
	for name, upgrade := range map[string][]string{
		"canonical":           {"websocket"},
		"mixed case":          {"WebSocket"},
		"token list":          {"h2c, websocket"},
		"two Upgrade headers": {"h2c", "websocket"},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/clusters/c-x/shell", nil)
			r.Header.Set("Connection", "Upgrade")
			for _, u := range upgrade {
				r.Header.Add("Upgrade", u)
			}
			r.Header.Set("Origin", "https://evil.example")
			r = r.WithContext(auth.WithPrincipal(r.Context(), sess))
			w := httptest.NewRecorder()
			mw.ServeHTTP(w, r)
			require.Equal(t, http.StatusForbidden, w.Code, "cross-site WebSocket upgrade with Upgrade %q", upgrade)
		})
	}
}

// X-Forwarded-For is believed only from trusted peers, and only up to the
// right-most untrusted hop (HUB_TRUSTED_PROXIES, doc 10 §15).
func TestClientIPSpoofing(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) {
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	})
	tests := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"untrusted peer claims a trusted chain", "203.0.113.5:1", []string{"198.51.100.1, 10.0.0.1"}, "203.0.113.5"},
		{"untrusted peer claims loopback", "203.0.113.5:1", []string{"127.0.0.1"}, "203.0.113.5"},
		{"untrusted peer in the trusted range's neighbour", "11.0.0.1:1", []string{"198.51.100.1"}, "11.0.0.1"},
		{"client-forged left entry is ignored", "10.0.0.2:1", []string{"1.1.1.1, 198.51.100.1"}, "198.51.100.1"},
		{"client forges a trusted hop to the left", "10.0.0.2:1", []string{"10.9.9.9, 198.51.100.1"}, "198.51.100.1"},
		{"two proxies", "10.0.0.2:1", []string{"198.51.100.1, 10.0.0.3"}, "198.51.100.1"},
		{"spaces and case", "10.0.0.2:1", []string{"  2001:DB8::5 ,10.0.0.3"}, "2001:db8::5"},
		{"mapped client address", "10.0.0.2:1", []string{"::ffff:198.51.100.1"}, "198.51.100.1"},
		{"empty XFF value", "10.0.0.2:1", []string{""}, "10.0.0.2"},
		{"remote without port", "203.0.113.5", nil, "203.0.113.5"},
		{"mapped trusted peer", "[::ffff:10.0.0.2]:1", []string{"198.51.100.1"}, "198.51.100.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remote
			for _, v := range tt.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			require.Equal(t, tt.want, h.srv.clientIP(r))
		})
	}

	// With no trusted proxies configured, XFF is never used.
	plain := newTestHub(t)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:5"
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	require.Equal(t, "127.0.0.1", plain.srv.clientIP(r))
}

// A store failure while authenticating is a 500 whose log and body hold no
// credential or credential hash (doc 10 §16).
func TestAuthStoreFailureLeaksNoSecrets(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	sessionID := strings.TrimPrefix(cookie, auth.SessionCookieName+"=")
	require.NoError(t, h.st.Close())

	var bodies strings.Builder
	for _, hdr := range [][]string{
		{"Cookie", cookie},
		{"Authorization", "Bearer " + h.adminToken},
		{"Cookie", cookie, "Origin", publicOrigin},
	} {
		method := http.MethodGet
		if len(hdr) > 2 {
			method = http.MethodPost
		}
		resp := h.send(t, method, "/api/v1/clusters", `{"name":"x"}`, hdr...)
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode, "a broken store is not a 401")
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		bodies.Write(b)
	}
	logs := h.logs.String()
	require.Contains(t, logs, "request failed")
	for _, secret := range []string{sessionID, h.adminToken, auth.HashSecret(sessionID), auth.HashSecret(h.adminToken)} {
		require.NotContains(t, logs, secret)
		require.NotContains(t, bodies.String(), secret)
	}
}

// Many clients at once on the same session and token: no races (run with
// -race), every request authenticated.
func TestConcurrentAuthentication(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	var wg sync.WaitGroup
	codes := make(chan int, 64)
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hdr := []string{"Cookie", cookie}
			if i%2 == 0 {
				hdr = []string{"Authorization", "Bearer " + h.adminToken}
			}
			req, err := http.NewRequest(http.MethodGet, h.http.URL+"/api/v1/clusters", nil)
			if err != nil {
				codes <- -1
				return
			}
			req.Header.Set(hdr[0], hdr[1])
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- -1
				return
			}
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		require.Equal(t, http.StatusOK, c)
	}
}
