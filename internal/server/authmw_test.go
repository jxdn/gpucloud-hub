package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
)

// send makes a request with exactly these headers: no default admin token.
func (h *testHub) send(t *testing.T, method, path, body string, hdr ...string) *http.Response {
	t.Helper()
	var rd *strings.Reader
	if body == "" {
		rd = strings.NewReader("")
	} else {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.http.URL+path, rd)
	require.NoError(t, err)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

const publicOrigin = "https://localhost:8443" // config.DefaultPublicURL

func TestUserAPINeedsAuthentication(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")

	for _, path := range []string{"/api/v1/clusters", "/api/v1/clusters/" + c.Cluster.ID, "/api/v1/events", "/api/v1/system/ca"} {
		resp := h.send(t, http.MethodGet, path, "")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, path)
		require.Equal(t, api.CodeUnauthenticated, readAPIError(t, resp).Code)
	}
	resp := h.send(t, http.MethodPost, "/api/v1/clusters", `{"name":"edge-2"}`, "Origin", publicOrigin)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// Public routes stay public (doc 10 §8).
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/healthz", "").StatusCode)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/readyz", "").StatusCode)
	require.Equal(t, http.StatusOK,
		h.send(t, http.MethodGet, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+c.Token, "").StatusCode)
}

func TestBearerAndCookie(t *testing.T) {
	h := newTestHub(t)
	viewer := h.addUser(t, "viewer1", api.RoleViewer)
	token := h.newToken(t, viewer.ID, "cli")
	cookie := h.newSession(t, viewer.ID)
	bogusToken := auth.APITokenPrefix + strings.Repeat("A", 40)
	bogusCookie := auth.SessionCookieName + "=" + auth.NewSessionID()

	tests := []struct {
		name string
		hdr  []string
		want int
	}{
		{"bearer token", []string{"Authorization", "Bearer " + token}, http.StatusOK},
		{"bearer scheme is case-insensitive", []string{"Authorization", "bearer " + token}, http.StatusOK},
		{"session cookie", []string{"Cookie", cookie}, http.StatusOK},
		{"both: the token wins", []string{"Authorization", "Bearer " + token, "Cookie", bogusCookie}, http.StatusOK},
		{"unknown token", []string{"Authorization", "Bearer " + bogusToken}, http.StatusUnauthorized},
		{"token without prefix", []string{"Authorization", "Bearer " + strings.TrimPrefix(token, auth.APITokenPrefix)}, http.StatusUnauthorized},
		{"basic auth", []string{"Authorization", "Basic YWRtaW46eA=="}, http.StatusUnauthorized},
		{"bad bearer, good cookie: no fallback", []string{"Authorization", "Bearer junk", "Cookie", cookie}, http.StatusUnauthorized},
		{"two authorization headers", []string{"Authorization", "Bearer " + token, "Authorization", "Bearer " + token}, http.StatusUnauthorized},
		{"unknown session", []string{"Cookie", bogusCookie}, http.StatusUnauthorized},
		{"malformed session", []string{"Cookie", auth.SessionCookieName + "=x"}, http.StatusUnauthorized},
		{"session ID as bearer", []string{"Authorization", "Bearer " + strings.TrimPrefix(cookie, auth.SessionCookieName+"=")}, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.send(t, http.MethodGet, "/api/v1/clusters", "", tt.hdr...)
			require.Equal(t, tt.want, resp.StatusCode)
			if tt.want == http.StatusUnauthorized {
				require.Equal(t, api.CodeUnauthenticated, readAPIError(t, resp).Code)
			}
		})
	}
}

func TestStaleSessionCookieIsCleared(t *testing.T) {
	h := newTestHub(t)
	resp := h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", auth.SessionCookieName+"="+auth.NewSessionID())
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	var cleared *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookieName {
			cleared = c
		}
	}
	require.NotNil(t, cleared)
	require.Empty(t, cleared.Value)
	require.Negative(t, cleared.MaxAge)
	require.True(t, cleared.HttpOnly)
	require.True(t, cleared.Secure)
}

func TestDisabledUserIsRejected(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	u := h.addUser(t, "op1", api.RoleOperator)
	token := h.newToken(t, u.ID, "cli")
	cookie := h.newSession(t, u.ID)
	ok := func(hdr ...string) int { return h.send(t, http.MethodGet, "/api/v1/clusters", "", hdr...).StatusCode }
	require.Equal(t, http.StatusOK, ok("Authorization", "Bearer "+token))
	require.Equal(t, http.StatusOK, ok("Cookie", cookie))

	_, err := h.auth.SetUserDisabled(ctx, u.ID, true, h.admin.Username, "192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, ok("Authorization", "Bearer "+token), "a disabled owner's token is rejected")
	require.Equal(t, http.StatusUnauthorized, ok("Cookie", cookie), "sessions were revoked")

	// Re-enabling brings the token back, but not the revoked session.
	_, err = h.auth.SetUserDisabled(ctx, u.ID, false, h.admin.Username, "192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, ok("Authorization", "Bearer "+token))
	require.Equal(t, http.StatusUnauthorized, ok("Cookie", cookie))
}

func TestExpiredTokenIsRejected(t *testing.T) {
	h := newTestHub(t)
	_, secret, err := h.auth.CreateAPIToken(context.Background(), auth.NewAPIToken{UserID: h.admin.ID, Name: "short", ExpiresIn: "1ms"})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	resp := h.send(t, http.MethodGet, "/api/v1/clusters", "", "Authorization", "Bearer "+secret)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestCSRF(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	n := 0
	create := func(hdr ...string) *http.Response {
		n++
		body := `{"name":"edge-` + string(rune('a'+n)) + `"}`
		return h.send(t, http.MethodPost, "/api/v1/clusters", body, append([]string{"Content-Type", "application/json"}, hdr...)...)
	}

	refused := map[string][]string{
		"cookie, no Origin, no Sec-Fetch-Site":   {"Cookie", cookie},
		"cookie, foreign Origin":                 {"Cookie", cookie, "Origin", "https://evil.example"},
		"cookie, look-alike Origin":              {"Cookie", cookie, "Origin", "https://localhost:8443.evil.example"},
		"cookie, other port":                     {"Cookie", cookie, "Origin", "https://localhost:9443"},
		"cookie, http instead of https":          {"Cookie", cookie, "Origin", "http://localhost:8443"},
		"cookie, null Origin":                    {"Cookie", cookie, "Origin", "null"},
		"cookie, cross-site fetch":               {"Cookie", cookie, "Sec-Fetch-Site", "cross-site"},
		"cookie, same-site is not same-origin":   {"Cookie", cookie, "Sec-Fetch-Site", "same-site"},
		"cookie, foreign Origin wins over fetch": {"Cookie", cookie, "Origin", "https://evil.example", "Sec-Fetch-Site", "same-origin"},
	}
	for name, hdr := range refused {
		t.Run(name, func(t *testing.T) {
			resp := create(hdr...)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)
		})
	}

	allowed := map[string][]string{
		"cookie, same Origin":                 {"Cookie", cookie, "Origin", publicOrigin},
		"cookie, same Origin, case and slash": {"Cookie", cookie, "Origin", "https://LocalHost:8443/"},
		"cookie, no Origin, same-origin":      {"Cookie", cookie, "Sec-Fetch-Site", "same-origin"},
		"bearer is exempt":                    {"Authorization", "Bearer " + h.adminToken, "Origin", "https://evil.example"},
		"bearer, no Origin":                   {"Authorization", "Bearer " + h.adminToken},
	}
	for name, hdr := range allowed {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, http.StatusCreated, create(hdr...).StatusCode)
		})
	}

	// DELETE is unsafe too; GET is not, unless it is a WebSocket upgrade.
	c := h.createCluster(t, "edge-del")
	resp := h.send(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "", "Cookie", cookie, "Origin", "https://evil.example")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, http.StatusOK,
		h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", cookie, "Origin", "https://evil.example").StatusCode)
	resp = h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", cookie, "Origin", "https://evil.example",
		"Connection", "Upgrade", "Upgrade", "websocket")
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "cross-site WebSocket hijacking")
	require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)
	resp = h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", cookie, "Origin", publicOrigin,
		"Connection", "Upgrade", "Upgrade", "websocket")
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestCSRFFollowsPublicURL(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) { c.PublicURL = "https://hub.example.test:443" })
	cookie := h.newSession(t, h.admin.ID)
	resp := h.send(t, http.MethodPost, "/api/v1/clusters", `{"name":"x1"}`, "Cookie", cookie, "Origin", "https://hub.example.test")
	require.Equal(t, http.StatusCreated, resp.StatusCode, "the default port is ignored")
	resp = h.send(t, http.MethodPost, "/api/v1/clusters", `{"name":"x2"}`, "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestPasswordChangeGate(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	u := h.addUser(t, "newbie", api.RoleOperator)
	require.NoError(t, h.st.SetUserPassword(ctx, u.ID, "$argon2id$x", true))
	cookie := h.newSession(t, u.ID)
	token := h.newToken(t, u.ID, "old-cli")

	for name, hdr := range map[string][]string{"session": {"Cookie", cookie}, "token": {"Authorization", "Bearer " + token}} {
		t.Run(name, func(t *testing.T) {
			resp := h.send(t, http.MethodGet, "/api/v1/clusters", "", hdr...)
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code)
		})
	}

	// The gate matches chi route patterns, so this goes through the router:
	// the allowed routes pass it (and then answer for themselves), the rest
	// are refused before their handlers or role checks.
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/auth/me", http.StatusOK},
		{http.MethodPost, "/api/v1/auth/password", http.StatusBadRequest}, // empty body: reached the handler
		{http.MethodGet, "/api/v1/auth/password", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/auth/me/", http.StatusNotFound},
		{http.MethodGet, "/api/v1/tokens", http.StatusForbidden},
		{http.MethodPost, "/api/v1/tokens", http.StatusForbidden},
		{http.MethodGet, "/api/v1/users", http.StatusForbidden},
		{http.MethodDelete, "/api/v1/tokens/t-whatever", http.StatusForbidden},
	} {
		resp := h.send(t, tc.method, tc.path, "", "Cookie", cookie, "Origin", publicOrigin)
		require.Equal(t, tc.want, resp.StatusCode, "%s %s", tc.method, tc.path)
		if tc.want == http.StatusForbidden {
			require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code, "%s %s", tc.method, tc.path)
		}
	}
	// Logout last: it ends the session.
	resp := h.send(t, http.MethodPost, "/api/v1/auth/logout", "", "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Outside the router there is no route pattern: refused, not allowed.
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	gate := h.srv.passwordChangeGate(next)
	call := func(p *auth.Principal, method, path string) int {
		r := httptest.NewRequest(method, path, nil)
		if p != nil {
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		}
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, r)
		return w.Code
	}
	must := &auth.Principal{UserID: u.ID, MustChangePassword: true, AuthMethod: auth.MethodSession}
	require.Equal(t, http.StatusForbidden, call(must, http.MethodGet, "/api/v1/auth/me"))
	normal := &auth.Principal{UserID: u.ID, AuthMethod: auth.MethodSession}
	require.Equal(t, http.StatusTeapot, call(normal, http.MethodPost, "/api/v1/tokens"))
	require.Equal(t, http.StatusTeapot, call(nil, http.MethodGet, "/api/v1/clusters"), "no principal: not the gate's business")
}

func TestRequireAction(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, a := range []auth.Action{auth.ActionSelf, auth.ActionView, auth.ActionDeploy, auth.ActionAdmin} {
		mw := requireAction(a)(next)
		for _, have := range append(slices.Clone(api.Roles), "root") {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r = r.WithContext(auth.WithPrincipal(r.Context(), &auth.Principal{Role: have}))
			w := httptest.NewRecorder()
			mw.ServeHTTP(w, r)
			if auth.Can(have, a) {
				require.Equal(t, http.StatusNoContent, w.Code, "%s may %s", have, a)
			} else {
				require.Equal(t, http.StatusForbidden, w.Code, "%s may not %s", have, a)
				require.Contains(t, w.Body.String(), `"code":"forbidden"`)
			}
		}
		w := httptest.NewRecorder()
		mw.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusUnauthorized, w.Code, "no principal")
	}
}

// byAction serves the full view to roles with the first action and the
// limited one to roles with only the second.
func TestByAction(t *testing.T) {
	status := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	h := byAction(auth.ActionView, status(http.StatusOK), auth.ActionCallInference, status(http.StatusAccepted))
	want := map[api.Role]int{
		api.RoleAdmin: http.StatusOK, api.RoleOperator: http.StatusOK, api.RoleViewer: http.StatusOK,
		api.RoleUser: http.StatusAccepted, "root": http.StatusForbidden,
	}
	for role, code := range want {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r = r.WithContext(auth.WithPrincipal(r.Context(), &auth.Principal{Role: role}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, code, w.Code, role)
	}
}

func TestRequireKubectl(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, role := range append(slices.Clone(api.Roles), "", "root") {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r = r.WithContext(auth.WithPrincipal(r.Context(), &auth.Principal{Role: role}))
		w := httptest.NewRecorder()
		requireKubectl(next).ServeHTTP(w, r)
		if api.KubeGroupForRole(role) != "" {
			require.Equal(t, http.StatusNoContent, w.Code, role)
		} else {
			require.Equal(t, http.StatusForbidden, w.Code, role)
			require.Contains(t, w.Body.String(), `"code":"no_kube_access"`)
		}
	}
}

func TestWriteAuthError(t *testing.T) {
	h := newTestHub(t)
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{auth.ErrInvalidCredentials, http.StatusUnauthorized, api.CodeInvalidCredentials},
		{auth.ErrUnauthenticated, http.StatusUnauthorized, api.CodeUnauthenticated},
		{auth.ErrAccountDisabled, http.StatusForbidden, api.CodeAccountDisabled},
		{auth.ErrNoAccess, http.StatusForbidden, api.CodeNoAccess},
		{auth.ErrLastAdmin, http.StatusConflict, api.CodeLastAdmin},
		{auth.ErrProviderDown, http.StatusServiceUnavailable, api.CodeProviderUnavailable},
		{&auth.RateLimitError{RetryAfter: 12 * time.Second}, http.StatusTooManyRequests, api.CodeRateLimited},
		{fmt.Errorf("wrapped: %w", auth.ErrLastAdmin), http.StatusConflict, api.CodeLastAdmin},
		{auth.ErrNotLocalUser, http.StatusConflict, api.CodeConflict},
		{&api.ValidationError{Fields: []api.FieldError{{Field: "newPassword", Message: "too short"}}}, http.StatusBadRequest, api.CodeValidation},
		{errors.New("disk on fire"), http.StatusInternalServerError, codeInternal},
	}
	for _, tt := range tests {
		w := httptest.NewRecorder()
		h.srv.writeAuthError(w, httptest.NewRequest(http.MethodPost, "/", nil), tt.err)
		require.Equal(t, tt.status, w.Code, "%v", tt.err)
		require.Contains(t, w.Body.String(), `"code":"`+tt.code+`"`)
	}
	w := httptest.NewRecorder()
	h.srv.writeAuthError(w, httptest.NewRequest(http.MethodPost, "/", nil), &auth.RateLimitError{RetryAfter: 1500 * time.Millisecond})
	require.Equal(t, "2", w.Header().Get("Retry-After"), "rounded up to whole seconds")
}

// The login limit (5/min per username and IP) ends in 429 rate_limited with Retry-After.
func TestLoginRateLimitIs429(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	meta := auth.LoginMeta{IP: "198.51.100.7"}
	for range auth.DefaultLoginsPerUserIP {
		_, err := h.auth.LoginPassword(ctx, "local", "admin", "wrong-password-123", meta)
		require.ErrorIs(t, err, auth.ErrInvalidCredentials)
	}
	_, err := h.auth.LoginPassword(ctx, "local", "admin", "wrong-password-123", meta)
	w := httptest.NewRecorder()
	h.srv.writeAuthError(w, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil), err)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Contains(t, w.Body.String(), `"code":"rate_limited"`)
	require.NotEmpty(t, w.Header().Get("Retry-After"))

	// Another username from the same IP still gets through (until the IP budget is spent).
	_, err = h.auth.LoginPassword(ctx, "local", "someone-else", "wrong-password-123", meta)
	require.ErrorIs(t, err, auth.ErrInvalidCredentials)
}

func TestClientIP(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) {
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	})
	tests := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"direct client", "203.0.113.5:1234", nil, "203.0.113.5"},
		{"untrusted peer's XFF is ignored", "203.0.113.5:1234", []string{"198.51.100.1"}, "203.0.113.5"},
		{"trusted proxy", "10.1.2.3:443", []string{"198.51.100.1"}, "198.51.100.1"},
		{"right-most untrusted hop", "10.1.2.3:443", []string{"6.6.6.6, 198.51.100.1, 10.9.9.9"}, "198.51.100.1"},
		{"several headers", "10.1.2.3:443", []string{"6.6.6.6", "198.51.100.1"}, "198.51.100.1"},
		{"trusted proxy, no XFF", "10.1.2.3:443", nil, "10.1.2.3"},
		{"garbage XFF", "10.1.2.3:443", []string{"not-an-ip"}, "10.1.2.3"},
		{"all hops trusted", "10.1.2.3:443", []string{"10.4.4.4"}, "10.4.4.4"},
		{"ipv6 loopback proxy", "[::1]:443", []string{"2001:db8::7"}, "2001:db8::7"},
		{"ipv4-mapped peer", "[::ffff:203.0.113.5]:1", nil, "203.0.113.5"},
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
}

// Never log session IDs, tokens or cookies (doc 10 §16).
func TestAccessLogHasNoCredentials(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	sessionID := strings.TrimPrefix(cookie, auth.SessionCookieName+"=")
	bogus := auth.APITokenPrefix + strings.Repeat("Z", 40)

	h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", cookie)
	h.send(t, http.MethodGet, "/api/v1/clusters", "", "Authorization", "Bearer "+h.adminToken)
	h.send(t, http.MethodGet, "/api/v1/clusters", "", "Authorization", "Bearer "+bogus, "Cookie", cookie)
	h.send(t, http.MethodPost, "/api/v1/clusters", `{"name":"x"}`, "Cookie", cookie, "Origin", "https://evil.example")
	h.send(t, http.MethodGet, "/api/v1/nope", "", "Cookie", cookie)

	logs := h.logs.String()
	require.Contains(t, logs, `"path":"/api/v1/clusters"`)
	for _, secret := range []string{sessionID, h.adminToken, bogus, auth.HashSecret(sessionID), "Bearer", auth.SessionCookieName} {
		require.NotContains(t, logs, secret)
	}
}
