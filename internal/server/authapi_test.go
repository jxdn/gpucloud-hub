package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// testPassword is a fresh password that passes the policy.
func testPassword() string { return "pw-" + rand.Text() }

// jsonBody marshals v for send.
func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// addLocalUser creates a local user with a password and returns it.
func (h *testHub) addLocalUser(t *testing.T, username string, role api.Role, password string, mustChange bool) store.User {
	t.Helper()
	u := h.addUser(t, username, role)
	h.setPassword(t, u.ID, password, mustChange)
	return u
}

// login signs in through the API and returns the Cookie header value.
func (h *testHub) login(t *testing.T, username, password string) string {
	t.Helper()
	resp := h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: username, Password: password}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	c := sessionCookie(resp)
	require.NotNil(t, c)
	return c.Name + "=" + c.Value
}

// sessionCookie returns the hub_session cookie the response sets, or nil.
func sessionCookie(resp *http.Response) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookieName {
			return c
		}
	}
	return nil
}

// events lists the events of one type, newest first.
func (h *testHub) events(t *testing.T, typ string) []api.Event {
	t.Helper()
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{Type: typ})
	require.NoError(t, err)
	return evs
}

func TestListProviders(t *testing.T) {
	h := newTestHub(t)
	resp := h.send(t, http.MethodGet, "/api/v1/auth/providers", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []api.ProviderInfo{{ID: "local", Type: "local", DisplayName: auth.LocalDisplayName}}, decode[[]api.ProviderInfo](t, resp))
}

func TestLogin(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	alice := h.addLocalUser(t, "alice", api.RoleOperator, pw, false)

	resp := h.send(t, http.MethodPost, "/api/v1/auth/login",
		jsonBody(t, api.LoginRequest{Provider: "local", Username: " Alice ", Password: pw}), "User-Agent", "test-browser")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	c := sessionCookie(resp)
	require.NotNil(t, c)
	require.True(t, c.HttpOnly)
	require.True(t, c.Secure)
	require.Equal(t, http.SameSiteLaxMode, c.SameSite)
	require.Equal(t, "/", c.Path)
	got := decode[api.LoginResponse](t, resp)
	require.Equal(t, alice.ID, got.User.ID)
	require.Equal(t, api.RoleOperator, got.User.Role)
	require.NotNil(t, got.User.LastLoginAt)
	require.NotContains(t, h.logs.String(), c.Value, "the session ID is never logged")

	me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", c.Name+"="+c.Value)
	require.Equal(t, http.StatusOK, me.StatusCode)
	require.Equal(t, alice.ID, decode[api.User](t, me).ID)

	evs := h.events(t, store.EventAuthLoginSucceeded)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// An empty provider means local; each login is a new session.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "alice", Password: pw}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEqual(t, c.Value, sessionCookie(resp).Value)
}

func TestLoginMustChangePassword(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "newbie", api.RoleViewer, pw, true)
	resp := h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "newbie", Password: pw}))
	require.Equal(t, http.StatusOK, resp.StatusCode, "login works; the gate limits what the session can do")
	require.True(t, decode[api.LoginResponse](t, resp).User.MustChangePassword)
}

func TestLoginFailures(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	off := h.addLocalUser(t, "off", api.RoleViewer, pw, false)
	require.NoError(t, h.st.SetUserDisabled(context.Background(), off.ID, true))

	tests := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"wrong password", jsonBody(t, api.LoginRequest{Username: "alice", Password: "wrong-" + pw}), 401, api.CodeInvalidCredentials},
		{"unknown user", jsonBody(t, api.LoginRequest{Username: "nobody", Password: pw}), 401, api.CodeInvalidCredentials},
		{"empty password", jsonBody(t, api.LoginRequest{Username: "alice"}), 401, api.CodeInvalidCredentials},
		{"unknown provider", jsonBody(t, api.LoginRequest{Provider: "corp-ad", Username: "alice", Password: pw}), 401, api.CodeInvalidCredentials},
		{"oversized username", jsonBody(t, api.LoginRequest{Username: strings.Repeat("a", api.MaxUsernameLen+1), Password: pw}), 401, api.CodeInvalidCredentials},
		{"disabled, right password", jsonBody(t, api.LoginRequest{Username: "off", Password: pw}), 403, api.CodeAccountDisabled},
		{"disabled, wrong password", jsonBody(t, api.LoginRequest{Username: "off", Password: "wrong-" + pw}), 401, api.CodeInvalidCredentials},
		{"not JSON", "{", 400, codeBadRequest},
		{"empty body", "", 400, codeBadRequest},
		{"over 1 MiB", `{"username":"` + strings.Repeat("a", maxBodyBytes) + `"}`, 413, codeTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.send(t, http.MethodPost, "/api/v1/auth/login", tt.body)
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
			require.Nil(t, sessionCookie(resp), "no session on failure")
		})
	}
	require.Len(t, h.events(t, store.EventAuthLoginDenied), 1)
	require.Len(t, h.events(t, store.EventAuthLoginFailed), 6)
	require.NotContains(t, h.logs.String(), pw, "passwords are never logged")
}

func TestLoginRateLimited(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	body := jsonBody(t, api.LoginRequest{Username: "alice", Password: "wrong-" + pw})
	for range auth.DefaultLoginsPerUserIP {
		require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodPost, "/api/v1/auth/login", body).StatusCode)
	}
	// Even the right password is refused now.
	resp := h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "alice", Password: pw}))
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, api.CodeRateLimited, readAPIError(t, resp).Code)
	require.NotEmpty(t, resp.Header.Get("Retry-After"))
	require.Nil(t, sessionCookie(resp))

	// POST /auth/token shares the budget.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, api.CreateTokenWithPasswordRequest{
		LoginRequest: api.LoginRequest{Username: "alice", Password: pw}, TokenName: "cli",
	}))
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
}

// failingProvider is a password provider whose directory is down.
type failingProvider struct{}

func (failingProvider) ID() string          { return "corp-ad" }
func (failingProvider) Type() string        { return "ldap" }
func (failingProvider) DisplayName() string { return "Corp AD" }
func (failingProvider) Authenticate(context.Context, string, string) (*auth.Identity, error) {
	return nil, auth.ErrProviderDown
}

func TestLoginProviderUnavailable(t *testing.T) {
	h := newTestHub(t)
	aopts := auth.OptionsFromConfig(h.srv.cfg, h.srv.log)
	aopts.FailDelay = func(context.Context) {}
	svc, err := auth.NewService(h.st, aopts, auth.NewLocal(h.st, h.hasher, h.srv.log), failingProvider{})
	require.NoError(t, err)
	srv := httptest.NewServer(New(h.srv.cfg, h.srv.log, h.st, svc, tunnel.NewRegistry(), h.srv.catalog, h.srv.notifier, nil).Handler())
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"provider":"corp-ad","username":"bob","password":"x"}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeProviderUnavailable, readAPIError(t, resp).Code)
}

func TestCreateTokenWithPassword(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	alice := h.addLocalUser(t, "alice", api.RoleOperator, pw, false)
	req := api.CreateTokenWithPasswordRequest{LoginRequest: api.LoginRequest{Username: "alice", Password: pw}, TokenName: "hubctl@laptop"}

	before := time.Now()
	resp := h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, req))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Nil(t, sessionCookie(resp), "no cookie")
	got := decode[api.CreateTokenResponse](t, resp)
	require.True(t, strings.HasPrefix(got.Secret, "hub_pat_"))
	require.Equal(t, "hubctl@laptop", got.Token.Name)
	require.Empty(t, got.Token.UserID)
	require.NotNil(t, got.Token.ExpiresAt)
	require.WithinDuration(t, before.Add(api.DefaultPasswordTokenExpiresIn), *got.Token.ExpiresAt, time.Minute, "default 720h")
	require.NotContains(t, h.logs.String(), got.Secret)

	me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+got.Secret)
	require.Equal(t, http.StatusOK, me.StatusCode)
	require.Equal(t, alice.ID, decode[api.User](t, me).ID)

	evs := h.events(t, store.EventAuthTokenCreated)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)
	require.Contains(t, evs[0].Message, `"hubctl@laptop"`)
	require.NotContains(t, evs[0].Message, got.Secret)

	// A chosen lifetime.
	req.TokenName, req.ExpiresIn = "short", "1h"
	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, req))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.WithinDuration(t, time.Now().Add(time.Hour), *decode[api.CreateTokenResponse](t, resp).Token.ExpiresAt, time.Minute)

	// The same name again.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, req))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodeConflict, readAPIError(t, resp).Code)
}

func TestCreateTokenWithPasswordFailures(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	h.addLocalUser(t, "newbie", api.RoleViewer, pw, true)
	login := api.LoginRequest{Username: "alice", Password: pw}

	tests := []struct {
		name   string
		req    api.CreateTokenWithPasswordRequest
		status int
		code   string
	}{
		{"no token name", api.CreateTokenWithPasswordRequest{LoginRequest: login}, 400, api.CodeValidation},
		{"bad expiresIn", api.CreateTokenWithPasswordRequest{LoginRequest: login, TokenName: "x", ExpiresIn: "soon"}, 400, api.CodeValidation},
		{"over the hub maximum", api.CreateTokenWithPasswordRequest{LoginRequest: login, TokenName: "x", ExpiresIn: "9000h"}, 400, api.CodeValidation},
		{"no expiry not allowed", api.CreateTokenWithPasswordRequest{LoginRequest: login, TokenName: "x", ExpiresIn: "0"}, 400, api.CodeValidation},
		{"wrong password", api.CreateTokenWithPasswordRequest{LoginRequest: api.LoginRequest{Username: "alice", Password: "nope-" + pw}, TokenName: "x"}, 401, api.CodeInvalidCredentials},
		{"must change password", api.CreateTokenWithPasswordRequest{LoginRequest: api.LoginRequest{Username: "newbie", Password: pw}, TokenName: "x"}, 403, api.CodePasswordChangeRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, tt.req))
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
		})
	}
	toks, err := h.st.ListAPITokens(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, toks, 1, "only the harness's admin token")
	require.Len(t, h.events(t, store.EventAuthLoginFailed), 1, "validation failures never reached the password check")
}

// With a hub maximum under 720h, the default lifetime is the hub's default.
func TestCreateTokenWithPasswordShortMaximum(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) { c.TokenMaxTTL, c.TokenDefaultTTL = 48*time.Hour, 24*time.Hour })
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	resp := h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, api.CreateTokenWithPasswordRequest{
		LoginRequest: api.LoginRequest{Username: "alice", Password: pw}, TokenName: "cli",
	}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.WithinDuration(t, time.Now().Add(24*time.Hour), *decode[api.CreateTokenResponse](t, resp).Token.ExpiresAt, time.Minute)
}

func TestLogout(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	cookie := h.login(t, "alice", pw)

	// CSRF applies.
	resp := h.send(t, http.MethodPost, "/api/v1/auth/logout", "", "Cookie", cookie, "Origin", "https://evil.example")
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)

	resp = h.send(t, http.MethodPost, "/api/v1/auth/logout", "", "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	c := sessionCookie(resp)
	require.NotNil(t, c)
	require.Empty(t, c.Value)
	require.Negative(t, c.MaxAge, "cleared")
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)

	evs := h.events(t, store.EventAuthLogout)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// A token has no session to end.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/logout", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)
	require.Equal(t, http.StatusOK, h.get(t, "/api/v1/auth/me").StatusCode, "the token still works")
}

func TestMe(t *testing.T) {
	h := newTestHub(t)
	resp := h.get(t, "/api/v1/auth/me")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	u := decode[api.User](t, resp)
	require.Equal(t, h.admin.ID, u.ID)
	require.Equal(t, api.RoleAdmin, u.Role)
	require.Equal(t, "local", u.ProviderID)

	resp = h.send(t, http.MethodGet, "/api/v1/auth/me", "")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, api.CodeUnauthenticated, readAPIError(t, resp).Code)
}

func TestChangePassword(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	pw, next := testPassword(), testPassword()
	alice := h.addLocalUser(t, "alice", api.RoleViewer, pw, true)
	cookie := h.login(t, "alice", pw)
	other := h.login(t, "alice", pw)
	token := h.newToken(t, alice.ID, "cli")
	change := func(t *testing.T, cur, nw string) *http.Response {
		return h.send(t, http.MethodPost, "/api/v1/auth/password",
			jsonBody(t, api.ChangePasswordRequest{CurrentPassword: cur, NewPassword: nw}), "Cookie", cookie, "Origin", publicOrigin)
	}

	// Gated until the change.
	require.Equal(t, http.StatusForbidden, h.send(t, http.MethodGet, "/api/v1/tokens", "", "Cookie", cookie).StatusCode)

	resp := change(t, "wrong-"+pw, next)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, api.CodeInvalidCredentials, readAPIError(t, resp).Code)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode,
		"a wrong current password doesn't end the session")

	for name, nw := range map[string]string{"too short": "short-pw", "common": "password1234", "too long": strings.Repeat("x", 129)} {
		t.Run(name, func(t *testing.T) {
			resp := change(t, pw, nw)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			e := readAPIError(t, resp)
			require.Equal(t, api.CodeValidation, e.Code)
			require.Contains(t, e.Error, "newPassword")
		})
	}

	resp = change(t, pw, next)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	u, err := h.st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	require.False(t, u.MustChangePassword)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/tokens", "", "Cookie", cookie).StatusCode, "this session continues, ungated")
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", other).StatusCode, "other sessions end")
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token).StatusCode, "tokens stay")

	evs := h.events(t, store.EventAuthPasswordChanged)
	require.Len(t, evs, 1)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// The stored hash is the new password's (the login budget is spent).
	u, err = h.st.GetUser(ctx, alice.ID)
	require.NoError(t, err)
	ok, _, err := h.hasher.Verify(u.PasswordHash, next)
	require.NoError(t, err)
	require.True(t, ok)
	ok, _, err = h.hasher.Verify(u.PasswordHash, pw)
	require.NoError(t, err)
	require.False(t, ok, "the old password is gone")
	require.NotContains(t, h.logs.String(), next)
}

func TestChangePasswordNeedsLocalSession(t *testing.T) {
	h := newTestHub(t)
	body := jsonBody(t, api.ChangePasswordRequest{CurrentPassword: "a", NewPassword: testPassword()})

	resp := h.send(t, http.MethodPost, "/api/v1/auth/password", body, "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "tokens can't change passwords")
	require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)

	// A directory user (inserted directly; LDAP comes later).
	dir, err := h.st.CreateUser(context.Background(), store.NewUser{
		ID: "u-dir0000001", ProviderID: "corp-ad", ExternalID: "guid-1", Username: "carol", Role: api.RoleViewer,
	})
	require.NoError(t, err)
	resp = h.send(t, http.MethodPost, "/api/v1/auth/password", body, "Cookie", h.newSession(t, dir.ID), "Origin", publicOrigin)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)

	// No CSRF Origin.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/password", body, "Cookie", h.newSession(t, h.admin.ID))
	require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)
}

func TestChangePasswordRateLimited(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	cookie := h.login(t, "alice", pw) // one attempt spent
	body := jsonBody(t, api.ChangePasswordRequest{CurrentPassword: "wrong-" + pw, NewPassword: testPassword()})
	for range auth.DefaultLoginsPerUserIP - 1 {
		resp := h.send(t, http.MethodPost, "/api/v1/auth/password", body, "Cookie", cookie, "Origin", publicOrigin)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}
	resp := h.send(t, http.MethodPost, "/api/v1/auth/password", body, "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.NotEmpty(t, resp.Header.Get("Retry-After"))
}

// An empty Authorization header is judged as a (bad) credential: 401, no
// fallback to the cookie, and the valid cookie is not cleared.
func TestEmptyAuthorizationKeepsCookie(t *testing.T) {
	h := newTestHub(t)
	cookie := h.newSession(t, h.admin.ID)
	resp := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "", "Cookie", cookie)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, api.CodeUnauthenticated, readAPIError(t, resp).Code)
	require.Nil(t, sessionCookie(resp), "the cookie is not cleared")
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)

	// A stale cookie on its own is still cleared.
	resp = h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", auth.SessionCookieName+"="+auth.NewSessionID())
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.NotNil(t, sessionCookie(resp))
}

// The gate decides on the route that will run, not on r.URL.Path: an escaped
// path whose decoded form is an allowed route, but which chi routes to
// another handler, is refused.
func TestPasswordChangeGateUsesRoutePattern(t *testing.T) {
	h := newTestHub(t)
	must := &auth.Principal{UserID: h.admin.ID, MustChangePassword: true, AuthMethod: auth.MethodToken}
	r := chi.NewRouter()
	r.Route(apiPrefix, func(r chi.Router) {
		// As in New: a Group, whose middleware runs once the route is known.
		// (On a Mux's own Use the pattern is still incomplete: the gate then
		// refuses everything for these users, failing closed.)
		r.Group(func(r chi.Router) {
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), must)))
				})
			}, h.srv.passwordChangeGate)
			r.Get(routeAuthMe, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
			r.Get("/{anything}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		})
	})
	call := func(target string) (int, *http.Request) {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, req
	}

	code, req := call("/api/v1/auth%2Fme")
	require.Equal(t, "/api/v1/auth/me", req.URL.Path, "the decoded path is the allowed one")
	require.Equal(t, http.StatusForbidden, code, "but chi routes it to /{anything}: refused")

	code, _ = call("/api/v1/auth/me")
	require.Equal(t, http.StatusTeapot, code)
	code, _ = call("/api/v1/other")
	require.Equal(t, http.StatusForbidden, code)
}

// POST /auth/login and /auth/token refuse cross-site browser requests; clients
// that send neither Origin nor Sec-Fetch-Site (hubctl, curl) pass.
func TestLoginCSRF(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	h.addLocalUser(t, "bob", api.RoleViewer, pw, false) // a second rate-limit budget
	login := jsonBody(t, api.LoginRequest{Username: "alice", Password: pw})
	token := func(name string) string {
		return jsonBody(t, api.CreateTokenWithPasswordRequest{LoginRequest: api.LoginRequest{Username: "bob", Password: pw}, TokenName: name})
	}

	refused := [][]string{
		{"Origin", "https://evil.example"},
		{"Origin", "null"},
		{"Origin", "https://localhost:8443.evil.example"},
		{"Origin", "http://localhost:8443"},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site"},
		{"Origin", "https://evil.example", "Sec-Fetch-Site", "same-origin"},
	}
	for _, hdr := range refused {
		for path, body := range map[string]string{"/api/v1/auth/login": login, "/api/v1/auth/token": token("x")} {
			resp := h.send(t, http.MethodPost, path, body, hdr...)
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %v", path, hdr)
			require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)
			require.Nil(t, sessionCookie(resp))
		}
	}
	require.Empty(t, h.events(t, store.EventAuthLoginSucceeded), "refused before the password check")
	require.Empty(t, h.events(t, store.EventAuthLoginFailed))

	allowed := [][]string{
		nil, // hubctl, curl
		{"Origin", publicOrigin},
		{"Origin", "HTTPS://LOCALHOST:8443"},
		{"Sec-Fetch-Site", "same-origin"},
		{"Origin", publicOrigin, "Sec-Fetch-Site", "same-origin"},
	}
	for i, hdr := range allowed {
		resp := h.send(t, http.MethodPost, "/api/v1/auth/login", login, hdr...)
		require.Equal(t, http.StatusOK, resp.StatusCode, "%v", hdr)
		resp = h.send(t, http.MethodPost, "/api/v1/auth/token", token(fmt.Sprint("cli-", i)), hdr...)
		require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", hdr)
	}
}
