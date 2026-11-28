package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Probes for AUTH-04/AUTH-05 (doc 10 §2, §4.4, §6, §8, §11, §14, §16).

// tokenIDs returns the IDs of a user's tokens.
func (h *testHub) tokenIDs(t *testing.T, userID string) []string {
	t.Helper()
	toks, err := h.st.ListAPITokens(context.Background(), userID)
	require.NoError(t, err)
	out := make([]string, len(toks))
	for i, tok := range toks {
		out[i] = tok.ID
	}
	return out
}

// readBody returns the whole response body.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// Viewers and operators, with tokens and with sessions, can't raise their
// own role, create or change users, reset or delete the admin, revoke the
// admin's tokens or read the admin token list. Nothing changes.
func TestProbeNoPrivilegeEscalation(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	adminTokenID := h.tokenIDs(t, h.admin.ID)[0]
	adminBefore, err := h.st.GetUser(ctx, h.admin.ID)
	require.NoError(t, err)

	for _, role := range []api.Role{api.RoleViewer, api.RoleOperator} {
		u := h.addUser(t, "low-"+string(role), role)
		token := h.newToken(t, u.ID, "cli")
		creds := map[string]func() []string{
			"token":   func() []string { return []string{"Authorization", "Bearer " + token} },
			"session": func() []string { return []string{"Cookie", h.newSession(t, u.ID), "Origin", publicOrigin} },
		}
		for how, cred := range creds {
			for _, tc := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodPatch, "/api/v1/users/" + u.ID, `{"role":"admin"}`, 403},
				{http.MethodPatch, "/api/v1/users/" + u.ID, `{"role":"admin","disabled":false}`, 403},
				{http.MethodPatch, "/api/v1/users/" + h.admin.ID, `{"role":"viewer"}`, 403},
				{http.MethodPatch, "/api/v1/users/" + h.admin.ID, `{"disabled":true}`, 403},
				{http.MethodPost, "/api/v1/users", `{"username":"sneaky","role":"admin","temporaryPassword":"correct-horse-battery-1"}`, 403},
				{http.MethodPost, "/api/v1/users/" + h.admin.ID + "/reset-password", "", 403},
				{http.MethodPost, "/api/v1/users/" + u.ID + "/reset-password", "", 403},
				{http.MethodDelete, "/api/v1/users/" + h.admin.ID, "", 403},
				{http.MethodGet, "/api/v1/users", "", 403},
				{http.MethodGet, "/api/v1/admin/tokens", "", 403},
				{http.MethodDelete, "/api/v1/tokens/" + adminTokenID, "", 404},
				{http.MethodPost, "/api/v1/clusters", `{"name":"sneaky"}`, 403},
			} {
				name := fmt.Sprintf("%s %s %s %s", role, how, tc.method, tc.path)
				resp := h.send(t, tc.method, tc.path, tc.body, cred()...)
				require.Equal(t, tc.status, resp.StatusCode, name)
				e := readAPIError(t, resp)
				if tc.status == 403 {
					require.Equal(t, api.CodeForbidden, e.Code, name)
				}
			}
		}
		got, err := h.st.GetUser(ctx, u.ID)
		require.NoError(t, err)
		require.Equal(t, role, got.Role, "role unchanged")
	}

	adminAfter, err := h.st.GetUser(ctx, h.admin.ID)
	require.NoError(t, err)
	require.Equal(t, adminBefore.Role, adminAfter.Role)
	require.Equal(t, adminBefore.Disabled, adminAfter.Disabled)
	require.Equal(t, adminBefore.PasswordHash, adminAfter.PasswordHash)
	require.Equal(t, adminBefore.MustChangePassword, adminAfter.MustChangePassword)
	_, err = h.st.GetUserByUsername(ctx, api.ProviderLocal, "sneaky")
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Contains(t, h.tokenIDs(t, h.admin.ID), adminTokenID, "the admin token survives")
	require.Equal(t, http.StatusOK, h.get(t, "/api/v1/users").StatusCode, "and still works as admin")
	for _, typ := range []string{store.EventAuthRoleChanged, store.EventAuthUserUpdated, store.EventAuthUserCreated,
		store.EventAuthUserDeleted, store.EventAuthPasswordReset, store.EventAuthTokenRevoked, store.EventClusterCreated} {
		require.Empty(t, h.events(t, typ), typ)
	}
}

// Below admin, an existing user or token ID answers exactly like a missing
// one (status and body, modulo the ID itself), so IDs can't be probed.
func TestProbeNoIDOracle(t *testing.T) {
	h := newTestHub(t)
	bob := h.addUser(t, "bob", api.RoleViewer)
	bobToken := h.newToken(t, bob.ID, "cli")
	mallory := h.addUser(t, "mallory", api.RoleOperator)
	malloryToken := h.newToken(t, mallory.ID, "cli")
	bobTokenID := h.tokenIDs(t, bob.ID)[0]
	adminTokenID := h.tokenIDs(t, h.admin.ID)[0]
	const missingUser, missingToken = "u-zzzzzzzzzz", "t-zzzzzzzzzz"

	type probe struct{ method, pattern, body, real, missing string }
	probes := []probe{
		{http.MethodPatch, "/api/v1/users/%s", `{"role":"admin"}`, h.admin.ID, missingUser},
		{http.MethodPost, "/api/v1/users/%s/reset-password", "", h.admin.ID, missingUser},
		{http.MethodDelete, "/api/v1/users/%s", "", h.admin.ID, missingUser},
		{http.MethodDelete, "/api/v1/tokens/%s", "", bobTokenID, missingToken},
		{http.MethodDelete, "/api/v1/tokens/%s", "", adminTokenID, missingToken},
	}
	callers := map[string][]string{
		"anonymous":     nil,
		"bad token":     {"Authorization", "Bearer hub_pat_" + strings.Repeat("A", 40)},
		"viewer":        {"Authorization", "Bearer " + bobToken},
		"other's owner": {"Authorization", "Bearer " + malloryToken},
	}
	for name, cred := range callers {
		for _, p := range probes {
			if name == "viewer" && p.real == bobTokenID {
				continue // bob owns it
			}
			a := h.send(t, p.method, fmt.Sprintf(p.pattern, p.real), p.body, cred...)
			b := h.send(t, p.method, fmt.Sprintf(p.pattern, p.missing), p.body, cred...)
			require.Equal(t, b.StatusCode, a.StatusCode, "%s %s", name, p.pattern)
			ab := strings.ReplaceAll(readBody(t, a), p.real, "ID")
			bb := strings.ReplaceAll(readBody(t, b), p.missing, "ID")
			require.Equal(t, bb, ab, "%s %s", name, p.pattern)
		}
	}
	require.Len(t, h.tokenIDs(t, bob.ID), 1, "nothing revoked")
	require.Len(t, h.tokenIDs(t, h.admin.ID), 1)
}

// Two admins demoting, disabling or deleting each other at the same time:
// exactly one wins, the other gets 409 last_admin (never a 500), and an
// enabled local admin always remains (doc 10 §4.4, A8). Run under -race.
func TestProbeLastAdminRaces(t *testing.T) {
	type op struct{ method, suffix, body string }
	ops := map[string][2]op{
		"demote each other":  {{http.MethodPatch, "", `{"role":"viewer"}`}, {http.MethodPatch, "", `{"role":"operator"}`}},
		"disable each other": {{http.MethodPatch, "", `{"disabled":true}`}, {http.MethodPatch, "", `{"disabled":true}`}},
		"delete each other":  {{http.MethodDelete, "", ""}, {http.MethodDelete, "", ""}},
		"delete vs demote":   {{http.MethodDelete, "", ""}, {http.MethodPatch, "", `{"role":"viewer","disabled":true}`}},
		"both delete self":   {{http.MethodDelete, "self", ""}, {http.MethodDelete, "self", ""}},
		"both demote self":   {{http.MethodPatch, "self", `{"role":"operator"}`}, {http.MethodPatch, "self", `{"disabled":true}`}},
	}
	for name, pair := range ops {
		t.Run(name, func(t *testing.T) {
			for range 10 {
				h := newTestHub(t)
				a := h.admin
				b := h.addUser(t, "admin2", api.RoleAdmin)
				tokens := [2]string{h.adminToken, h.newToken(t, b.ID, "cli")}
				users := [2]store.User{a, b}

				var wg sync.WaitGroup
				start := make(chan struct{})
				codes := make([]int, 2)
				for i := range 2 {
					target := users[1-i].ID
					if pair[i].suffix == "self" {
						target = users[i].ID
					}
					req, err := http.NewRequest(pair[i].method, h.http.URL+"/api/v1/users/"+target, strings.NewReader(pair[i].body))
					require.NoError(t, err)
					req.Header.Set("Authorization", "Bearer "+tokens[i])
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						resp, err := http.DefaultClient.Do(req)
						if err != nil {
							codes[i] = -1
							return
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						codes[i] = resp.StatusCode
					}()
				}
				close(start)
				wg.Wait()

				n, err := h.st.CountEnabledLocalAdmins(context.Background())
				require.NoError(t, err)
				require.Equal(t, 1, n, "codes %v", codes)
				sorted := slices.Clone(codes)
				sort.Ints(sorted)
				require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, sorted[0], "codes %v", codes)
				// The loser: 409 last_admin, or 401/403 when the winner already
				// deleted, disabled or demoted the loser's own account.
				require.Contains(t, []int{http.StatusConflict, http.StatusUnauthorized, http.StatusForbidden}, sorted[1], "codes %v", codes)
			}
		})
	}
}

// Many admins deleting each other concurrently never delete the last one.
func TestProbeLastAdminStampede(t *testing.T) {
	h := newTestHub(t)
	admins := []store.User{h.admin}
	tokens := []string{h.adminToken}
	for i := range 5 {
		u := h.addUser(t, fmt.Sprintf("admin%d", i+2), api.RoleAdmin)
		admins = append(admins, u)
		tokens = append(tokens, h.newToken(t, u.ID, "cli"))
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	seen := map[int]int{}
	for i := range admins {
		for j := range admins {
			if i == j {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req, _ := http.NewRequest(http.MethodDelete, h.http.URL+"/api/v1/users/"+admins[j].ID, nil)
				req.Header.Set("Authorization", "Bearer "+tokens[i])
				resp, err := http.DefaultClient.Do(req)
				code := -1
				if err == nil {
					code = resp.StatusCode
					_ = resp.Body.Close()
				}
				mu.Lock()
				seen[code]++
				mu.Unlock()
			}()
		}
	}
	close(start)
	wg.Wait()
	n, err := h.st.CountEnabledLocalAdmins(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n, "outcomes %v", seen)
	for code := range seen {
		// 204 deleted, 409 last admin, 404 already deleted, 401 caller deleted, 403 never.
		require.Contains(t, []int{204, 409, 404, 401}, code, "outcomes %v", seen)
	}
}

// Temporary passwords, token secrets and session IDs are returned once, by
// the call that made them, and appear in no later response, event or log.
func TestProbeSecretsShownOnce(t *testing.T) {
	h := newTestHub(t)
	var secrets []string

	resp := h.asAdmin(t, http.MethodPost, "/api/v1/users", `{"username":"bob","role":"viewer"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	created := decode[api.CreateUserResponse](t, resp)
	secrets = append(secrets, created.TemporaryPassword)

	resp = h.asAdmin(t, http.MethodPost, "/api/v1/users/"+created.User.ID+"/reset-password", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	temp := decode[api.ResetPasswordResponse](t, resp).TemporaryPassword
	secrets = append(secrets, temp)

	cookie := h.login(t, "bob", temp)
	secrets = append(secrets, strings.TrimPrefix(cookie, auth.SessionCookieName+"="))
	chosen := testPassword()
	resp = h.send(t, http.MethodPost, "/api/v1/auth/password",
		jsonBody(t, api.ChangePasswordRequest{CurrentPassword: temp, NewPassword: chosen}), "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	secrets = append(secrets, chosen)

	resp = h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"laptop"}`, "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	secrets = append(secrets, decode[api.CreateTokenResponse](t, resp).Secret)

	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, api.CreateTokenWithPasswordRequest{
		LoginRequest: api.LoginRequest{Username: "bob", Password: chosen}, TokenName: "hubctl",
	}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	cliSecret := decode[api.CreateTokenResponse](t, resp).Secret
	secrets = append(secrets, cliSecret)

	// Every read the API offers, as admin and as bob.
	var bodies []string
	for _, p := range []string{"/api/v1/users", "/api/v1/admin/tokens", "/api/v1/tokens", "/api/v1/events?limit=500", "/api/v1/auth/me"} {
		bodies = append(bodies, readBody(t, h.get(t, p)))
		r := h.send(t, http.MethodGet, p, "", "Authorization", "Bearer "+cliSecret)
		bodies = append(bodies, readBody(t, r))
	}
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{Limit: store.MaxEventLimit})
	require.NoError(t, err)
	for _, e := range evs {
		bodies = append(bodies, e.Message, e.Actor, e.IP)
	}
	logs := h.logs.String()
	for _, s := range secrets {
		require.NotEmpty(t, s)
		require.NotContains(t, logs, s, "logs")
		for _, b := range bodies {
			require.NotContains(t, b, s)
		}
	}
	for _, b := range bodies {
		require.NotContains(t, b, "temporaryPassword")
		require.NotContains(t, b, `"secret"`)
		require.NotContains(t, b, "$argon2id$")
	}
}

// After a role change, disable, password reset or deletion the user's
// sessions fail on the very next request; tokens follow the new state.
func TestProbeCredentialChangesBiteImmediately(t *testing.T) {
	tests := []struct {
		name      string
		do        func(t *testing.T, h *testHub, id string) *http.Response
		tokenCode int    // status of GET /api/v1/clusters with the token afterwards
		tokenErr  string // its code when not 200
		meRole    api.Role
	}{
		{"promote", func(t *testing.T, h *testHub, id string) *http.Response {
			return h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+id, `{"role":"admin"}`)
		}, 200, "", api.RoleAdmin},
		{"demote", func(t *testing.T, h *testHub, id string) *http.Response {
			return h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+id, `{"role":"viewer"}`)
		}, 200, "", api.RoleViewer},
		{"disable", func(t *testing.T, h *testHub, id string) *http.Response {
			return h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+id, `{"disabled":true}`)
		}, 401, api.CodeUnauthenticated, ""},
		{"reset password", func(t *testing.T, h *testHub, id string) *http.Response {
			return h.asAdmin(t, http.MethodPost, "/api/v1/users/"+id+"/reset-password", "")
		}, 403, api.CodePasswordChangeRequired, api.RoleOperator},
		{"delete", func(t *testing.T, h *testHub, id string) *http.Response {
			return h.asAdmin(t, http.MethodDelete, "/api/v1/users/"+id, "")
		}, 401, api.CodeUnauthenticated, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHub(t)
			pw := testPassword()
			u := h.addLocalUser(t, "target", api.RoleOperator, pw, false)
			cookies := []string{h.login(t, "target", pw), h.newSession(t, u.ID)}
			token := h.newToken(t, u.ID, "cli")
			for _, c := range cookies {
				require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", c).StatusCode)
			}

			resp := tt.do(t, h, u.ID)
			require.Less(t, resp.StatusCode, 300)

			for _, c := range cookies {
				r := h.send(t, http.MethodGet, "/api/v1/clusters", "", "Cookie", c)
				require.Equal(t, http.StatusUnauthorized, r.StatusCode, "session ended")
				require.NotNil(t, sessionCookie(r), "and its cookie is cleared")
			}
			r := h.send(t, http.MethodGet, "/api/v1/clusters", "", "Authorization", "Bearer "+token)
			require.Equal(t, tt.tokenCode, r.StatusCode)
			if tt.tokenErr != "" {
				require.Equal(t, tt.tokenErr, readAPIError(t, r).Code)
			}
			if tt.meRole != "" {
				me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token)
				require.Equal(t, http.StatusOK, me.StatusCode)
				require.Equal(t, tt.meRole, decode[api.User](t, me).Role)
			}
		})
	}
}

// Credentials of a deleted user never work for a new user with the same name.
func TestProbeDeletedUserCredentialsStayDead(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	old := h.addLocalUser(t, "reuse", api.RoleAdmin, pw, false)
	oldToken := h.newToken(t, old.ID, "cli")
	oldCookie := h.login(t, "reuse", pw)
	require.Equal(t, http.StatusNoContent, h.asAdmin(t, http.MethodDelete, "/api/v1/users/"+old.ID, "").StatusCode)

	fresh := h.addLocalUser(t, "reuse", api.RoleAdmin, pw, false)
	require.NotEqual(t, old.ID, fresh.ID)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/users", "", "Authorization", "Bearer "+oldToken).StatusCode)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/users", "", "Cookie", oldCookie).StatusCode)
	toks := decode[[]api.APIToken](t, h.get(t, "/api/v1/admin/tokens"))
	for _, tok := range toks {
		require.NotEqual(t, old.ID, tok.UserID, "deleted user's tokens are gone from the admin list")
	}
}

// csrfTarget returns a path with real IDs and a request body that would succeed for an admin, so a
// missing CSRF check would show up as a state change.
func csrfTarget(t *testing.T, h *testHub, method, pattern string, ids map[string]string) (string, string) {
	t.Helper()
	var path string
	switch {
	case strings.HasPrefix(pattern, "/api/v1/users/{id}"):
		path = strings.ReplaceAll(pattern, "{id}", ids["user"])
	case strings.HasPrefix(pattern, "/api/v1/tokens/{id}"):
		path = strings.ReplaceAll(pattern, "{id}", ids["token"])
	case strings.HasPrefix(pattern, "/api/v1/clusters/{id}"):
		path = strings.ReplaceAll(pattern, "{id}", ids["cluster"])
	case strings.HasPrefix(pattern, "/ep/{endpointId}"):
		path = matrixPath(pattern) // the endpoint proxy tests use a real, Ready endpoint
	default:
		path = strings.ReplaceAll(pattern, "{id}", "zz-missing")
	}
	body := map[string]string{
		"POST /api/v1/clusters":      `{"name":"csrf-cluster"}`,
		"POST /api/v1/users":         `{"username":"csrfuser","role":"admin"}`,
		"PATCH /api/v1/users/{id}":   `{"role":"admin"}`,
		"POST /api/v1/tokens":        `{"name":"csrf-token"}`,
		"POST /api/v1/auth/password": jsonBody(t, api.ChangePasswordRequest{CurrentPassword: "x", NewPassword: testPassword()}),
	}[method+" "+pattern]
	return path, body
}

// Every unsafe route that takes a session cookie refuses a cross-site or
// unlabelled request with 403 csrf before doing anything (doc 10 §6). The
// cases come from routeMatrix, so new routes are covered automatically.
func TestProbeCSRFEveryUnsafeRoute(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	bob := h.addUser(t, "bob", api.RoleViewer)
	h.newToken(t, bob.ID, "cli")
	c := h.createCluster(t, "keep-me")
	ids := map[string]string{"user": bob.ID, "token": h.tokenIDs(t, bob.ID)[0], "cluster": c.Cluster.ID}
	adminCookie := h.newSession(t, h.admin.ID)
	eventsBefore, err := h.st.ListEvents(ctx, store.EventFilter{Limit: store.MaxEventLimit})
	require.NoError(t, err)

	bad := [][]string{
		nil,
		{"Origin", "https://evil.example"},
		{"Origin", "null"},
		{"Origin", "https://localhost:8443.evil.example"},
		{"Origin", "http://localhost:8443"},
		{"Origin", "https://localhost"},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site"},
		{"Sec-Fetch-Site", "none"},
		{"Origin", "https://evil.example", "Sec-Fetch-Site", "same-origin"},
	}
	n := 0
	for _, rt := range routeMatrix {
		if safeMethod(rt.method) || rt.access == public || rt.access == agentToken || rt.access == agentAuth || rt.access == tokenOnly {
			continue
		}
		n++
		path, body := csrfTarget(t, h, rt.method, rt.pattern, ids)
		for _, hdr := range bad {
			resp := h.send(t, rt.method, path, body, append([]string{"Cookie", adminCookie}, hdr...)...)
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %s %v", rt.method, rt.pattern, hdr)
			require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code, "%s %s %v", rt.method, rt.pattern, hdr)
		}
	}
	require.GreaterOrEqual(t, n, 10, "the generator found the unsafe routes")

	eventsAfter, err := h.st.ListEvents(ctx, store.EventFilter{Limit: store.MaxEventLimit})
	require.NoError(t, err)
	require.Equal(t, len(eventsBefore), len(eventsAfter), "nothing happened")
	got, err := h.st.GetUser(ctx, bob.ID)
	require.NoError(t, err)
	require.Equal(t, api.RoleViewer, got.Role)
	require.Len(t, h.tokenIDs(t, bob.ID), 1)
	_, err = h.st.GetCluster(ctx, c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", adminCookie).StatusCode, "session kept")

	// Bearer tokens are exempt even with a foreign Origin.
	resp := h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"x"}`, "Authorization", "Bearer "+h.adminToken, "Origin", "https://evil.example")
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

// A user who must change their password reaches only GET /auth/me, POST
// /auth/password and POST /auth/logout, with a session or a token, on every
// route the router has (doc 10 §4.3). Generated from routeMatrix.
func TestProbeMustChangeGateEveryRoute(t *testing.T) {
	h := newTestHub(t)
	must := h.addUser(t, "admin2", api.RoleAdmin)
	h.setPassword(t, must.ID, testPassword(), true)
	token := h.newToken(t, must.ID, "cli")

	allowed := map[string]bool{
		"GET /api/v1/auth/me": true, "POST /api/v1/auth/password": true, "POST /api/v1/auth/logout": true,
	}
	for _, rt := range routeMatrix {
		if rt.access == public || rt.access == agentToken || rt.access == agentAuth {
			continue // no user credentials: the gate doesn't apply
		}
		path := matrixPath(rt.pattern)
		for how, cred := range map[string][]string{
			"token":   {"Authorization", "Bearer " + token},
			"session": {"Cookie", h.newSession(t, must.ID), "Origin", publicOrigin},
		} {
			resp := h.send(t, rt.method, path, "{}", cred...)
			key := rt.method + " " + rt.pattern
			if rt.access == tokenOnly {
				if how == "session" {
					require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s: no cookies", how, key)
					continue
				}
				require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %s", how, key)
				if rt.method != http.MethodHead {
					require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code, "%s %s", how, key)
				}
				continue
			}
			if allowed[key] {
				if resp.StatusCode == http.StatusForbidden {
					require.NotEqual(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code, "%s %s", how, key)
				}
				continue
			}
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %s", how, key)
			if rt.method != http.MethodHead { // no body
				require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code, "%s %s", how, key)
			}
		}
	}
}

// Below admin, the event allowlist is a strict prefix match on "cluster."
// and "endpoint.": lookalike types stay hidden, LIKE wildcards are literal,
// the limit counts only visible events and IPs are blank (doc 10 §14).
func TestProbeEventVisibilityLookalikes(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	viewer := h.addUser(t, "viewer", api.RoleViewer)
	token := h.newToken(t, viewer.ID, "cli")
	get := func(t *testing.T, q string) []api.Event {
		resp := h.send(t, http.MethodGet, "/api/v1/events"+q, "", "Authorization", "Bearer "+token)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return decode[[]api.Event](t, resp)
	}

	visible := []string{"cluster.created", "endpoint.ready", "cluster.", "endpoint.x.y"}
	hidden := []string{
		"cluster", "endpoint", "clusterx.created", "endpoints.ready", "Cluster.created", "CLUSTER.CREATED",
		"Endpoint.ready", " cluster.created", "xcluster.created", "auth.cluster.created", "cluster_created",
		"cluster%", "cluster_", "endpoint%", "ëndpoint.ready", "сluster.created", // Cyrillic с
		"", "k8s.request", "shell.opened", "auth.login_failed",
	}
	for _, typ := range visible {
		_, err := h.st.AddEvent(ctx, api.Event{Type: typ, Message: "v " + typ, Actor: "local:admin", IP: "192.0.2.7"})
		require.NoError(t, err)
	}
	for _, typ := range hidden {
		_, err := h.st.AddEvent(ctx, api.Event{Type: typ, Message: "h " + typ, Actor: "local:admin", IP: "192.0.2.8"})
		require.NoError(t, err)
	}

	evs := get(t, "")
	var types []string
	for _, e := range evs {
		types = append(types, e.Type)
		require.Empty(t, e.IP)
		require.Equal(t, "local:admin", e.Actor)
	}
	require.ElementsMatch(t, visible, types)

	for _, q := range []string{"?type=cluster.%25", "?type=cluster._reated", "?type=%25", "?type=cluster", "?type=Cluster.created"} {
		require.Empty(t, get(t, q), q)
	}
	for _, q := range []string{"?type=cluster.%25", "?type=cluster._reated", "?type=%25", "?type=_luster.created"} {
		require.Empty(t, decode[[]api.Event](t, h.get(t, "/api/v1/events"+q)), "admin: %s is exact, not a pattern", q)
	}
	require.Len(t, get(t, "?actor=local:admin"), len(visible), "actor filter can't widen the allowlist")
	require.Len(t, get(t, "?type=auth.login_failed&type=cluster.created"), 0, "only the first type counts")

	// Limit: hundreds of newer hidden events don't push visible ones out.
	for i := range store.MaxEventLimit + 10 {
		_, err := h.st.AddEvent(ctx, api.Event{Type: store.EventAuthLoginFailed, Message: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	require.Len(t, get(t, ""), len(visible))
	got := get(t, "?limit=2")
	require.Len(t, got, 2)
	require.Equal(t, visible[3], got[0].Type, "newest visible first")
	require.Len(t, decode[[]api.Event](t, h.get(t, "/api/v1/events?limit=2")), 2)
	require.Equal(t, store.EventAuthLoginFailed, decode[[]api.Event](t, h.get(t, "/api/v1/events?limit=1"))[0].Type, "admins see auth events")
}

// Anonymous answers for an unknown path, a wrong method and a real protected
// route are identical: status, body and header names. A stale cookie is
// cleared the same way everywhere. Timing is the same order of magnitude.
func TestProbeUnknownPathNoOracle(t *testing.T) {
	h := newTestHub(t)
	targets := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users"},          // real, admin
		{http.MethodGet, "/api/v1/clusters"},       // real, viewer
		{http.MethodGet, "/api/v1/nope"},           // unknown
		{http.MethodGet, "/api/v1/users/u-x/nope"}, // unknown below a real prefix
		{http.MethodPut, "/api/v1/users"},          // wrong method
		{http.MethodDelete, "/api/v1/tokens"},      // wrong method
		{http.MethodHead, "/api/v1/users"},         // wrong method, no body
		{http.MethodOptions, "/api/v1/users"},
	}
	for _, cred := range [][]string{
		nil,
		{"Authorization", "Bearer hub_pat_" + strings.Repeat("B", 40)},
		{"Authorization", "Basic YWRtaW46YWRtaW4="},
		{"Cookie", auth.SessionCookieName + "=" + auth.NewSessionID()},
	} {
		var refBody, refHeaders, refCookie string
		for i, tg := range targets {
			resp := h.send(t, tg.method, tg.path, "", cred...)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s %v", tg.method, tg.path, cred)
			body := readBody(t, resp)
			var names []string
			for k := range resp.Header {
				if k != "Date" && k != "X-Request-Id" && k != "Content-Length" {
					names = append(names, k)
				}
			}
			sort.Strings(names)
			cookie := fmt.Sprint(sessionCookie(resp) != nil)
			if tg.method == http.MethodHead {
				require.Empty(t, body)
				body = refBody
			}
			if i == 0 {
				refBody, refHeaders, refCookie = body, strings.Join(names, ","), cookie
				continue
			}
			require.Equal(t, refBody, body, "%s %s %v", tg.method, tg.path, cred)
			require.Equal(t, refHeaders, strings.Join(names, ","), "%s %s %v", tg.method, tg.path, cred)
			require.Equal(t, refCookie, cookie, "%s %s %v", tg.method, tg.path, cred)
			require.Empty(t, resp.Header.Get("Allow"), "no Allow header reveals the route")
		}
	}

	if testing.Short() {
		return
	}
	// Coarse timing: in-process, interleaved, median of many runs.
	handler := h.srv.Handler()
	median := func(method, path string, hdr ...string) time.Duration {
		var ds []time.Duration
		for range 300 {
			req := httptest.NewRequest(method, path, nil)
			for i := 0; i+1 < len(hdr); i += 2 {
				req.Header.Set(hdr[i], hdr[i+1])
			}
			start := time.Now()
			handler.ServeHTTP(httptest.NewRecorder(), req)
			ds = append(ds, time.Since(start))
		}
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	for _, cred := range [][]string{nil, {"Authorization", "Bearer hub_pat_" + strings.Repeat("C", 40)}} {
		protected := median(http.MethodGet, "/api/v1/users", cred...)
		unknown := median(http.MethodGet, "/api/v1/nope", cred...)
		ratio := float64(protected) / float64(unknown)
		require.True(t, ratio > 0.25 && ratio < 4, "protected %v vs unknown %v (%v)", protected, unknown, cred)
	}
}

// Unknown JSON fields can't make a hidden (ephemeral) token, a token for
// someone else, or a user without the forced password change.
func TestProbeIgnoredFieldsGrantNothing(t *testing.T) {
	h := newTestHub(t)
	bob := h.addUser(t, "bob", api.RoleViewer)
	token := h.newToken(t, bob.ID, "cli")
	resp := h.send(t, http.MethodPost, "/api/v1/tokens",
		`{"name":"hidden","ephemeral":true,"Ephemeral":true,"userId":"`+h.admin.ID+`","UserID":"`+h.admin.ID+`"}`,
		"Authorization", "Bearer "+token)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	secret := decode[api.CreateTokenResponse](t, resp).Secret
	me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+secret)
	require.Equal(t, bob.ID, decode[api.User](t, me).ID, "the token is bob's")
	found := false
	for _, tok := range decode[[]api.APIToken](t, h.get(t, "/api/v1/admin/tokens")) {
		if tok.Name == "hidden" {
			found = true
			require.Equal(t, bob.ID, tok.UserID)
		}
	}
	require.True(t, found, "not ephemeral: admins can see it")

	resp = h.asAdmin(t, http.MethodPost, "/api/v1/users", `{"username":"carl","role":"viewer","mustChangePassword":false,"MustChangePassword":false}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.True(t, decode[api.CreateUserResponse](t, resp).User.MustChangePassword)

	for _, body := range []string{`{"role":null}`, `{"role":""}`, `{"disabled":"true"}`, `{"role":"Admin"}`, `{"mustChangePassword":false}`} {
		resp = h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+bob.ID, body)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
	}
}
