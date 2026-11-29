package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
)

// access is who may call a route (doc 10 §2, §8, §11).
type access int

const (
	public      access = iota // no credentials
	agentToken                // the cluster's install token in the query; user credentials don't count
	agentAuth                 // the cluster's agent token as a bearer plus X-Hub-Cluster-ID; user credentials don't count
	sessionOnly               // any role, but only with a browser session
	tokenOnly                 // any role, but only with a bearer API token; others get 401 as a Kubernetes Status
	inference                 // any role, session or token; anonymous callers get 401 in OpenAI format
	viewer                    // at least this role, session or token
	operator
	admin
)

func (a access) String() string {
	return [...]string{"public", "agent token", "agent auth", "session only", "token only", "inference", "viewer", "operator", "admin"}[a]
}

// routeMatrix is the authorization table for every route the hub registers.
// TestRouteMatrixCoversEveryRoute fails when a route is added without an
// entry here, or an entry outlives its route.
type route struct {
	method, pattern string
	access          access
}

// k8sRoutes are the kube proxy's methods (k8sMethods) on /k8s/{clusterId}/*.
func k8sRoutes() []route {
	var out []route
	for _, m := range k8sMethods {
		out = append(out, route{m, "/k8s/{clusterId}/*", tokenOnly})
	}
	return out
}

// epRoutes are the inference proxy's methods (epMethods) on /ep/{endpointId}/*.
func epRoutes() []route {
	var out []route
	for _, m := range epMethods {
		out = append(out, route{m, "/ep/{endpointId}/*", inference})
	}
	return out
}

var routeMatrix = slices.Concat([]route{
	{http.MethodGet, "/healthz", public},
	{http.MethodGet, "/readyz", public},
	{http.MethodGet, "/ca.pem", public},

	{http.MethodGet, "/api/v1/auth/providers", public},
	{http.MethodPost, "/api/v1/auth/login", public},
	{http.MethodPost, "/api/v1/auth/token", public},
	{http.MethodGet, "/api/v1/clusters/{id}/install.yaml", agentToken},

	{http.MethodGet, "/api/v1/auth/me", viewer},
	{http.MethodPost, "/api/v1/auth/logout", sessionOnly},
	{http.MethodPost, "/api/v1/auth/password", sessionOnly},
	{http.MethodGet, "/api/v1/tokens", viewer},
	{http.MethodPost, "/api/v1/tokens", viewer},
	{http.MethodDelete, "/api/v1/tokens/{id}", viewer}, // and then owner or admin: 404 for others
	{http.MethodGet, "/api/v1/clusters", viewer},
	{http.MethodGet, "/api/v1/clusters/{id}", viewer},
	{http.MethodGet, "/api/v1/events", viewer},
	{http.MethodGet, "/api/v1/system/ca", viewer},
	{http.MethodGet, "/api/v1/system/status", viewer},
	{http.MethodGet, "/api/v1/usage", viewer},            // own usage only below admin: 403 for another userId
	{http.MethodGet, "/api/v1/usage/export.csv", viewer}, // the same
	{http.MethodGet, "/api/v1/runtimes", viewer},
	{http.MethodGet, "/api/v1/inference", viewer},
	{http.MethodGet, "/api/v1/inference/{id}", viewer},

	{http.MethodPost, "/api/v1/inference", operator},
	{http.MethodDelete, "/api/v1/inference/{id}", operator},

	{http.MethodPost, "/api/v1/clusters", admin},
	{http.MethodDelete, "/api/v1/clusters/{id}", admin},
	{http.MethodGet, "/api/v1/clusters/{id}/shell", admin}, // WebSocket; plus the Origin check for cookies
	{http.MethodGet, "/api/v1/admin/tokens", admin},
	{http.MethodGet, "/api/v1/users", admin},
	{http.MethodPost, "/api/v1/users", admin},
	{http.MethodPatch, "/api/v1/users/{id}", admin},
	{http.MethodPost, "/api/v1/users/{id}/reset-password", admin},
	{http.MethodDelete, "/api/v1/users/{id}", admin},

	{http.MethodGet, "/agent/v1/tunnel", agentAuth},
	{http.MethodGet, "/agent/v1/desired", agentAuth},
	{http.MethodPost, "/agent/v1/status", agentAuth},
}, k8sRoutes(), epRoutes())

// matrixPath fills a route pattern with IDs that don't exist.
func matrixPath(pattern string) string {
	return strings.NewReplacer("{id}", "zz-missing", "{clusterId}", "zz-missing", "{endpointId}", "zz-missing", "*", "api/v1/pods").Replace(pattern)
}

func readK8sStatus(t *testing.T, resp *http.Response) k8sStatus {
	t.Helper()
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var st k8sStatus
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&st))
	return st
}

// TestRouteMatrixCoversEveryRoute compares routeMatrix with the router.
func TestRouteMatrixCoversEveryRoute(t *testing.T) {
	h := newTestHub(t)
	var registered []string
	err := chi.Walk(h.srv.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered = append(registered, method+" "+route)
		return nil
	})
	require.NoError(t, err)
	var listed []string
	for _, rt := range routeMatrix {
		listed = append(listed, rt.method+" "+rt.pattern)
	}
	sort.Strings(registered)
	sort.Strings(listed)
	require.Equal(t, listed, registered, "every route needs exactly one routeMatrix entry")
}

// caller is one way of calling the API.
type caller struct {
	name   string
	role   api.Role // "" = anonymous
	method string   // auth.MethodSession or auth.MethodToken
	creds  func(t *testing.T) []string
}

// TestAuthzMatrix calls every route as anonymous and as viewer, operator and
// admin, each with a token and with a session, and checks 401, 403 or
// allowed (anything else). IDs in paths don't exist and bodies are invalid,
// so allowed calls change nothing: authorization runs before the handler.
func TestAuthzMatrix(t *testing.T) {
	h := newTestHub(t)
	callers := []caller{{name: "anonymous", creds: func(*testing.T) []string { return nil }}}
	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator, api.RoleAdmin} {
		u := h.admin
		if role != api.RoleAdmin {
			u = h.addUser(t, string(role), role)
		}
		token := h.newToken(t, u.ID, "matrix")
		callers = append(callers,
			caller{name: string(role) + " token", role: role, method: auth.MethodToken, creds: func(*testing.T) []string {
				return []string{"Authorization", "Bearer " + token}
			}},
			// A fresh session per request: logout ends the one it is given.
			caller{name: string(role) + " session", role: role, method: auth.MethodSession, creds: func(t *testing.T) []string {
				return []string{"Cookie", h.newSession(t, u.ID), "Origin", publicOrigin}
			}},
		)
	}

	for _, rt := range routeMatrix {
		path := matrixPath(rt.pattern)
		for _, c := range callers {
			name := fmt.Sprintf("%s %s as %s", rt.method, rt.pattern, c.name)
			t.Run(name, func(t *testing.T) {
				resp := h.send(t, rt.method, path, "[]", c.creds(t)...)
				want := expectedOutcome(rt.access, c)
				switch want {
				case "401":
					require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s needs %s", name, rt.access)
					switch {
					case rt.method == http.MethodHead: // no body
					case rt.access == tokenOnly:
						st := readK8sStatus(t, resp)
						require.Equal(t, "Status", st.Kind)
						require.Equal(t, "Unauthorized", st.Reason)
						require.Equal(t, http.StatusUnauthorized, st.Code)
					case rt.access == inference:
						require.Equal(t, "invalid_api_key", readOpenAIError(t, resp).Error.Code)
					default:
						require.Equal(t, api.CodeUnauthenticated, readAPIError(t, resp).Code)
					}
				case "403":
					require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s needs %s", name, rt.access)
					require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)
				default:
					require.NotContains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, resp.StatusCode, "%s is allowed (%s)", name, rt.access)
					require.NotEqual(t, http.StatusMethodNotAllowed, resp.StatusCode, "the route exists")
					if resp.StatusCode == http.StatusNotFound && rt.method != http.MethodHead {
						require.NotEqual(t, "not found", readAPIError(t, resp).Error, "a handler answered, not the router")
					}
				}
			})
		}
	}
}

// expectedOutcome is "401", "403" or "allowed".
func expectedOutcome(a access, c caller) string {
	switch {
	case a == public:
		return "allowed"
	case a == agentToken:
		return "403" // without the install token, whoever calls
	case a == agentAuth:
		return "401" // without the agent token and cluster ID, whoever calls (spec 09 §7.1)
	case a == tokenOnly && c.method != auth.MethodToken:
		return "401" // anonymous or a session cookie (doc 10 §8)
	case a == tokenOnly:
		return "allowed" // any role; Kubernetes RBAC decides after impersonation
	case c.role == "":
		return "401"
	case a == inference:
		return "allowed" // any role; the portal's "Try it" uses the session (doc 10 §8)
	case a == sessionOnly && c.method != auth.MethodSession:
		return "403"
	case a == sessionOnly:
		return "allowed"
	}
	need := map[access]api.Role{viewer: api.RoleViewer, operator: api.RoleOperator, admin: api.RoleAdmin}[a]
	if auth.AtLeast(c.role, need) {
		return "allowed"
	}
	return "403"
}

// Under /api/v1, anonymous callers get 401 for unknown paths and methods, so
// the user API can't be mapped without credentials. Signed-in callers get
// the real 404 or 405, and so does anyone on the public routes.
func TestAPIUnknownRoutes(t *testing.T) {
	h := newTestHub(t)
	tests := []struct {
		method, path string
		anon, signed int
	}{
		{http.MethodGet, "/api/v1/nope", 401, 404},
		{http.MethodGet, "/api/v1", 401, 404},
		{http.MethodGet, "/api/v1/", 401, 404},
		{http.MethodGet, "/api/v1/clusters/x/y", 401, 404},
		{http.MethodGet, "/api/v1/users/x/nope", 401, 404},
		{http.MethodPut, "/api/v1/clusters", 401, 405},
		{http.MethodPost, "/api/v1/users/x", 401, 405},
		{http.MethodGet, "/api/v1/auth/logout", 401, 405},
		{http.MethodGet, "/api/v1/auth/login", 405, 405},
		{http.MethodPut, "/api/v1/auth/providers", 405, 405},
		{http.MethodDelete, "/api/v1/auth/token", 405, 405},
		{http.MethodPost, "/api/v1/clusters/x/install.yaml", 405, 405},
		{http.MethodGet, "/nope", 404, 404},
		{http.MethodPost, "/healthz", 405, 405},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			resp := h.send(t, tt.method, tt.path, "")
			require.Equal(t, tt.anon, resp.StatusCode, "anonymous")
			e := readAPIError(t, resp)
			if tt.anon == 401 {
				require.Equal(t, api.CodeUnauthenticated, e.Code)
			}
			resp = h.send(t, tt.method, tt.path, "", "Authorization", "Bearer "+h.adminToken)
			require.Equal(t, tt.signed, resp.StatusCode, "signed in")
		})
	}

	// A bad token is still 401 on unknown paths; a stale cookie alone is cleared.
	resp := h.send(t, http.MethodGet, "/api/v1/nope", "", "Authorization", "Bearer hub_pat_nope")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp = h.send(t, http.MethodGet, "/api/v1/nope", "", "Cookie", auth.SessionCookieName+"="+auth.NewSessionID())
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.NotNil(t, sessionCookie(resp))
}

func TestIsPublicAPIPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/auth/providers":              true,
		"/auth/login":                  true,
		"/auth/token":                  true,
		"/clusters/c-1/install.yaml":   true,
		"/clusters//install.yaml":      false,
		"/clusters/c-1/x/install.yaml": false,
		"/auth/me":                     false,
		"/clusters":                    false,
		"":                             false,
	} {
		require.Equal(t, want, isPublicAPIPath(p), p)
	}
}
