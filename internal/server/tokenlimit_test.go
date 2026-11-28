package server

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// TestTokenLimitRoutes: POST /api/v1/tokens and POST /api/v1/auth/token
// (hubctl login) answer 409 once the user holds MaxActiveTokensPerUser active
// tokens (doc 10 §7). A web-shell token doesn't count; revoking frees a slot.
func TestTokenLimitRoutes(t *testing.T) {
	h := newTestHub(t)
	pw := testPassword()
	alice := h.addLocalUser(t, "alice", api.RoleViewer, pw, false)
	_, _, err := h.auth.CreateShellToken(context.Background(), alice.ID, auth.ShellTokenTTL)
	require.NoError(t, err)

	// Fill up through the store (the API's creation rate limit would slow this down).
	bearer := h.newToken(t, alice.ID, "t00")
	for i := 1; i < auth.MaxActiveTokensPerUser-1; i++ {
		h.newToken(t, alice.ID, fmt.Sprintf("t%02d", i))
	}
	asAlice := []string{"Authorization", "Bearer " + bearer, "Content-Type", "application/json"}

	// The last free slot works, ephemeral token or not.
	resp := h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"last"}`, asAlice...)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	last := decode[api.CreateTokenResponse](t, resp)

	resp = h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"one-too-many"}`, asAlice...)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeConflict, e.Code)
	require.Equal(t, fmt.Sprintf("you already have %d active API tokens, the most one user may hold; revoke an old token first",
		auth.MaxActiveTokensPerUser), e.Error)

	login := api.CreateTokenWithPasswordRequest{LoginRequest: api.LoginRequest{Username: "alice", Password: pw}, TokenName: "hubctl@laptop"}
	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, login))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Contains(t, readAPIError(t, resp).Error, "revoke an old token first")

	// Others are not affected.
	resp = h.do(t, http.MethodPost, "/api/v1/tokens", `{"name":"admin-cli"}`) // as admin
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	// Revoking one frees a slot for hubctl login.
	resp = h.send(t, http.MethodDelete, "/api/v1/tokens/"+last.Token.ID, "", asAlice...)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp = h.send(t, http.MethodPost, "/api/v1/auth/token", jsonBody(t, login))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NotContains(t, h.logs.String(), bearer, "tokens are never logged")

	require.Len(t, h.events(t, store.EventAuthTokenCreated), 3, "refused tokens record no auth.token_created")
}
