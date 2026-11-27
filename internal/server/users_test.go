package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// asAdmin sends a request as the harness admin (bearer token).
func (h *testHub) asAdmin(t *testing.T, method, path, body string) *http.Response {
	t.Helper()
	return h.send(t, method, path, body, "Authorization", "Bearer "+h.adminToken)
}

// addDirectoryUser inserts a non-local user, as an LDAP login will (AUTH-07).
func (h *testHub) addDirectoryUser(t *testing.T, username string, role api.Role) store.User {
	t.Helper()
	u, err := h.st.CreateUser(context.Background(), store.NewUser{
		ID: "u-dir" + username, ProviderID: "corp-ad", ExternalID: "guid-" + username, Username: username, Role: role,
	})
	require.NoError(t, err)
	return u
}

func ptr[T any](v T) *T { return &v }

func TestUserRoutesAreAdminOnly(t *testing.T) {
	h := newTestHub(t)
	op := h.addUser(t, "op", api.RoleOperator)
	token := h.newToken(t, op.ID, "cli")
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodPatch, "/api/v1/users/" + op.ID},
		{http.MethodPost, "/api/v1/users/" + op.ID + "/reset-password"},
		{http.MethodDelete, "/api/v1/users/" + op.ID},
		{http.MethodGet, "/api/v1/admin/tokens"},
	} {
		resp := h.send(t, tc.method, tc.path, `{"role":"admin"}`, "Authorization", "Bearer "+token)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s %s", tc.method, tc.path)
		require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code)

		resp = h.send(t, tc.method, tc.path, "")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s", tc.method, tc.path)
	}
	got, err := h.st.GetUser(context.Background(), op.ID)
	require.NoError(t, err)
	require.Equal(t, api.RoleOperator, got.Role, "nothing changed")
}

func TestListUsers(t *testing.T) {
	h := newTestHub(t)
	h.addUser(t, "bob", api.RoleViewer)
	h.addDirectoryUser(t, "carol", api.RoleOperator)
	resp := h.asAdmin(t, http.MethodGet, "/api/v1/users", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	us := decode[[]api.User](t, resp)
	require.Len(t, us, 3)
	require.Equal(t, "corp-ad", us[0].ProviderID)
	require.Equal(t, []string{"carol", "admin", "bob"}, []string{us[0].Username, us[1].Username, us[2].Username})
}

func TestCreateUser(t *testing.T) {
	h := newTestHub(t)
	resp := h.asAdmin(t, http.MethodPost, "/api/v1/users", jsonBody(t, api.CreateUserRequest{
		Username: " Bob ", DisplayName: "Bob B", Email: "bob@example.com", Role: api.RoleOperator,
	}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	got := decode[api.CreateUserResponse](t, resp)
	require.Equal(t, "/api/v1/users/"+got.User.ID, resp.Header.Get("Location"))
	require.Equal(t, "bob", got.User.Username)
	require.Equal(t, "local", got.User.ProviderID)
	require.Equal(t, api.RoleOperator, got.User.Role)
	require.True(t, got.User.MustChangePassword)
	require.Len(t, got.TemporaryPassword, 20, "generated")
	require.NotContains(t, h.logs.String(), got.TemporaryPassword)

	evs := h.events(t, store.EventAuthUserCreated)
	require.Len(t, evs, 1)
	require.Equal(t, "user local:bob created with role operator", evs[0].Message)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// The temporary password works, and the user must change it.
	resp = h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "bob", Password: got.TemporaryPassword}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, decode[api.LoginResponse](t, resp).User.MustChangePassword)

	// A chosen temporary password.
	pw := testPassword()
	resp = h.asAdmin(t, http.MethodPost, "/api/v1/users", jsonBody(t, api.CreateUserRequest{Username: "dave", Role: api.RoleViewer, TemporaryPassword: pw}))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, pw, decode[api.CreateUserResponse](t, resp).TemporaryPassword)
}

func TestCreateUserErrors(t *testing.T) {
	h := newTestHub(t)
	tests := []struct {
		name   string
		req    api.CreateUserRequest
		status int
		code   string
	}{
		{"bad username", api.CreateUserRequest{Username: "-bob", Role: api.RoleViewer}, 400, api.CodeValidation},
		{"bad role", api.CreateUserRequest{Username: "bob", Role: "root"}, 400, api.CodeValidation},
		{"weak temporary password", api.CreateUserRequest{Username: "bob", Role: api.RoleViewer, TemporaryPassword: "short"}, 400, api.CodeValidation},
		{"common temporary password", api.CreateUserRequest{Username: "bob", Role: api.RoleViewer, TemporaryPassword: "password1234"}, 400, api.CodeValidation},
		{"taken", api.CreateUserRequest{Username: "ADMIN", Role: api.RoleViewer}, 409, api.CodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.asAdmin(t, http.MethodPost, "/api/v1/users", jsonBody(t, tt.req))
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
		})
	}
	us, err := h.st.ListUsers(context.Background())
	require.NoError(t, err)
	require.Len(t, us, 1)
	require.Empty(t, h.events(t, store.EventAuthUserCreated))
}

func TestUpdateUserRole(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	bob := h.addUser(t, "bob", api.RoleViewer)
	cookie := h.newSession(t, bob.ID)
	token := h.newToken(t, bob.ID, "cli")

	resp := h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+bob.ID, jsonBody(t, api.UpdateUserRequest{Role: ptr(api.RoleOperator)}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, api.RoleOperator, decode[api.User](t, resp).Role)

	// Doc 10 §6: a role change deletes the user's sessions; tokens act with
	// the new role.
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)
	me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token)
	require.Equal(t, api.RoleOperator, decode[api.User](t, me).Role)

	evs := h.events(t, store.EventAuthRoleChanged)
	require.Len(t, evs, 1)
	require.Equal(t, "user local:bob role changed from viewer to operator", evs[0].Message)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// The same role again changes nothing: no event, sessions kept.
	cookie = h.newSession(t, bob.ID)
	resp = h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+bob.ID, jsonBody(t, api.UpdateUserRequest{Role: ptr(api.RoleOperator)}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, h.events(t, store.EventAuthRoleChanged), 1)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)

	got, err := h.st.GetUser(ctx, bob.ID)
	require.NoError(t, err)
	require.Equal(t, api.RoleOperator, got.Role)
}

func TestUpdateUserDisable(t *testing.T) {
	h := newTestHub(t)
	bob := h.addUser(t, "bob", api.RoleViewer)
	cookie := h.newSession(t, bob.ID)
	token := h.newToken(t, bob.ID, "cli")

	resp := h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+bob.ID, `{"disabled":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, decode[api.User](t, resp).Disabled)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token).StatusCode)

	resp = h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+bob.ID, `{"disabled":false}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.False(t, decode[api.User](t, resp).Disabled)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token).StatusCode, "tokens work again")

	evs := h.events(t, store.EventAuthUserUpdated)
	require.Len(t, evs, 2)
	require.Equal(t, "user local:bob enabled", evs[0].Message)
	require.Equal(t, "user local:bob disabled", evs[1].Message)
	require.Equal(t, "local:admin", evs[1].Actor)
	require.Equal(t, "127.0.0.1", evs[1].IP)
}

func TestUpdateUserErrors(t *testing.T) {
	h := newTestHub(t)
	carol := h.addDirectoryUser(t, "carol", api.RoleViewer)
	tests := []struct {
		name, id, body string
		status         int
		code           string
	}{
		{"empty update", h.admin.ID, `{}`, 400, api.CodeValidation},
		{"bad role", h.admin.ID, `{"role":"root"}`, 400, api.CodeValidation},
		{"unknown user", "u-zzzzzzzzzz", `{"disabled":true}`, 404, api.CodeNotFound},
		{"demote the last admin", h.admin.ID, `{"role":"operator"}`, 409, api.CodeLastAdmin},
		{"disable the last admin", h.admin.ID, `{"disabled":true}`, 409, api.CodeLastAdmin},
		{"role of a directory user", carol.ID, `{"role":"admin"}`, 409, api.CodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+tt.id, tt.body)
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
		})
	}
	// A directory user can still be disabled.
	resp := h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+carol.ID, `{"disabled":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	// A refused update changes nothing, not even the half that was allowed.
	h.addUser(t, "bob", api.RoleViewer)
	resp = h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+h.admin.ID, `{"role":"viewer","disabled":false}`)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Empty(t, h.events(t, store.EventAuthRoleChanged))
}

// With a second enabled local admin, the first may be demoted, even by
// themselves; a directory admin doesn't count (doc 10 §4.4).
func TestLastAdminGuard(t *testing.T) {
	h := newTestHub(t)
	h.addDirectoryUser(t, "diradmin", api.RoleAdmin)
	off := h.addUser(t, "offadmin", api.RoleAdmin)
	require.NoError(t, h.st.SetUserDisabled(context.Background(), off.ID, true))
	resp := h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+h.admin.ID, `{"role":"viewer"}`)
	require.Equal(t, http.StatusConflict, resp.StatusCode, "directory and disabled admins don't count")

	// Enabling the other admin makes it possible.
	require.Equal(t, http.StatusOK, h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+off.ID, `{"disabled":false}`).StatusCode)
	resp = h.asAdmin(t, http.MethodPatch, "/api/v1/users/"+h.admin.ID, `{"role":"viewer"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	// The admin token now acts as a viewer.
	require.Equal(t, http.StatusForbidden, h.asAdmin(t, http.MethodGet, "/api/v1/users", "").StatusCode)

	// The remaining admin can't leave by any route.
	offToken := h.newToken(t, off.ID, "cli")
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/v1/users/" + off.ID, `{"role":"operator"}`},
		{http.MethodPatch, "/api/v1/users/" + off.ID, `{"disabled":true}`},
		{http.MethodDelete, "/api/v1/users/" + off.ID, ""},
	} {
		resp := h.send(t, tc.method, tc.path, tc.body, "Authorization", "Bearer "+offToken)
		require.Equal(t, http.StatusConflict, resp.StatusCode, "%s %s", tc.method, tc.body)
		require.Equal(t, api.CodeLastAdmin, readAPIError(t, resp).Code)
	}
}

func TestResetPassword(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	pw := testPassword()
	bob := h.addLocalUser(t, "bob", api.RoleViewer, pw, false)
	cookie := h.login(t, "bob", pw)

	resp := h.asAdmin(t, http.MethodPost, "/api/v1/users/"+bob.ID+"/reset-password", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	temp := decode[api.ResetPasswordResponse](t, resp).TemporaryPassword
	require.Len(t, temp, 20)
	require.NotContains(t, h.logs.String(), temp)

	got, err := h.st.GetUser(ctx, bob.ID)
	require.NoError(t, err)
	require.True(t, got.MustChangePassword)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode, "sessions deleted")

	evs := h.events(t, store.EventAuthPasswordReset)
	require.Len(t, evs, 1)
	require.Equal(t, "password reset for user local:bob", evs[0].Message)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	bad := h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "bob", Password: pw}))
	require.Equal(t, http.StatusUnauthorized, bad.StatusCode, "the old password is gone")
	resp = h.send(t, http.MethodPost, "/api/v1/auth/login", jsonBody(t, api.LoginRequest{Username: "bob", Password: temp}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, decode[api.LoginResponse](t, resp).User.MustChangePassword)

	// A second reset gives a different password.
	resp = h.asAdmin(t, http.MethodPost, "/api/v1/users/"+bob.ID+"/reset-password", "")
	require.NotEqual(t, temp, decode[api.ResetPasswordResponse](t, resp).TemporaryPassword)
}

func TestResetPasswordErrors(t *testing.T) {
	h := newTestHub(t)
	carol := h.addDirectoryUser(t, "carol", api.RoleViewer)
	resp := h.asAdmin(t, http.MethodPost, "/api/v1/users/"+carol.ID+"/reset-password", "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodeConflict, readAPIError(t, resp).Code)
	resp = h.asAdmin(t, http.MethodPost, "/api/v1/users/u-zzzzzzzzzz/reset-password", "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Empty(t, h.events(t, store.EventAuthPasswordReset))
}

func TestDeleteUser(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	bob := h.addUser(t, "bob", api.RoleOperator)
	cookie := h.newSession(t, bob.ID)
	token := h.newToken(t, bob.ID, "cli")

	resp := h.asAdmin(t, http.MethodDelete, "/api/v1/users/"+bob.ID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	_, err := h.st.GetUser(ctx, bob.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token).StatusCode)
	toks, err := h.st.ListAPITokens(ctx, bob.ID)
	require.NoError(t, err)
	require.Empty(t, toks)

	evs := h.events(t, store.EventAuthUserDeleted)
	require.Len(t, evs, 1)
	require.Equal(t, "user local:bob deleted", evs[0].Message)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	resp = h.asAdmin(t, http.MethodDelete, "/api/v1/users/"+bob.ID, "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp = h.asAdmin(t, http.MethodDelete, "/api/v1/users/"+h.admin.ID, "")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodeLastAdmin, readAPIError(t, resp).Code)
}

// An admin may delete their own account while another enabled local admin
// remains. Their session ends and its cookie is cleared.
func TestDeleteOwnAccount(t *testing.T) {
	h := newTestHub(t)
	second := h.addUser(t, "admin2", api.RoleAdmin)
	cookie := h.newSession(t, second.ID)
	resp := h.send(t, http.MethodDelete, "/api/v1/users/"+second.ID, "", "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	c := sessionCookie(resp)
	require.NotNil(t, c)
	require.Negative(t, c.MaxAge)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Cookie", cookie).StatusCode)

	// Deleting someone else leaves the caller's cookie alone.
	third := h.addUser(t, "admin3", api.RoleAdmin)
	resp = h.send(t, http.MethodDelete, "/api/v1/users/"+third.ID, "", "Cookie", h.newSession(t, h.admin.ID), "Origin", publicOrigin)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Nil(t, sessionCookie(resp))
}
