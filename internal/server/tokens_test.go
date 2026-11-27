package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

func TestCreateAndListOwnTokens(t *testing.T) {
	h := newTestHub(t)
	bob := h.addUser(t, "bob", api.RoleViewer)
	bobToken := h.newToken(t, bob.ID, "bob-cli")
	cookie := h.newSession(t, bob.ID)

	before := time.Now()
	resp := h.send(t, http.MethodPost, "/api/v1/tokens", `{"name":"notebook"}`, "Cookie", cookie, "Origin", publicOrigin)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	got := decode[api.CreateTokenResponse](t, resp)
	require.True(t, strings.HasPrefix(got.Secret, "hub_pat_"))
	require.Equal(t, got.Secret[len("hub_pat_"):][:12], got.Token.Prefix)
	require.Empty(t, got.Token.UserID)
	require.WithinDuration(t, before.Add(90*24*time.Hour), *got.Token.ExpiresAt, time.Minute, "hub default 90 days")
	require.NotContains(t, h.logs.String(), got.Secret)

	me := h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+got.Secret)
	require.Equal(t, bob.ID, decode[api.User](t, me).ID)

	evs := h.events(t, store.EventAuthTokenCreated)
	require.Len(t, evs, 1)
	require.Equal(t, "local:bob", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)
	require.Contains(t, evs[0].Message, `"notebook" (`+got.Token.Prefix+`...) created for local:bob`)

	// The list holds bob's tokens only, without userId, newest first.
	resp = h.send(t, http.MethodGet, "/api/v1/tokens", "", "Authorization", "Bearer "+bobToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	toks := decode[[]api.APIToken](t, resp)
	require.Len(t, toks, 2)
	require.Equal(t, "notebook", toks[0].Name)
	require.Equal(t, "bob-cli", toks[1].Name)
	for _, tok := range toks {
		require.Empty(t, tok.UserID)
	}
	require.NotNil(t, toks[1].LastUsedAt, "used just now")

	// An empty list is [], not null.
	nobody := h.addUser(t, "nobody", api.RoleViewer)
	resp = h.send(t, http.MethodGet, "/api/v1/tokens", "", "Cookie", h.newSession(t, nobody.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "[]\n", string(raw))
}

func TestCreateTokenErrors(t *testing.T) {
	h := newTestHub(t)
	tests := []struct {
		name, body string
		status     int
		code       string
	}{
		{"no name", `{}`, 400, api.CodeValidation},
		{"blank name", `{"name":"  "}`, 400, api.CodeValidation},
		{"bad expiresIn", `{"name":"x","expiresIn":"tomorrow"}`, 400, api.CodeValidation},
		{"negative", `{"name":"x","expiresIn":"-1h"}`, 400, api.CodeValidation},
		{"no expiry not allowed", `{"name":"x","expiresIn":"0"}`, 400, api.CodeValidation},
		{"duplicate name", `{"name":"test-admin"}`, 409, api.CodeConflict},
		{"not JSON", `nope`, 400, codeBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(t, http.MethodPost, "/api/v1/tokens", tt.body)
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
		})
	}
	require.Empty(t, h.events(t, store.EventAuthTokenCreated))
}

func TestCreateTokenHubLimits(t *testing.T) {
	h := newTestHub(t, func(c *config.Config) {
		c.TokenAllowNoExpiry = true
		c.TokenMaxTTL = 48 * time.Hour
		c.TokenDefaultTTL = 24 * time.Hour
	})
	resp := h.do(t, http.MethodPost, "/api/v1/tokens", `{"name":"forever","expiresIn":"0"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Nil(t, decode[api.CreateTokenResponse](t, resp).Token.ExpiresAt, "no expiry")

	resp = h.do(t, http.MethodPost, "/api/v1/tokens", `{"name":"long","expiresIn":"72h"}`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeValidation, e.Code)
	require.Contains(t, e.Error, "expiresIn")
}

func TestRevokeToken(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	bob := h.addUser(t, "bob", api.RoleOperator)
	bobToken := h.newToken(t, bob.ID, "cli")
	spare := h.newToken(t, bob.ID, "spare")
	mallory := h.addUser(t, "mallory", api.RoleOperator)
	malloryToken := h.newToken(t, mallory.ID, "cli")
	bobToks, err := h.st.ListAPITokens(ctx, bob.ID)
	require.NoError(t, err)
	spareID, cliID := bobToks[0].ID, bobToks[1].ID
	require.Equal(t, "spare", bobToks[0].Name)

	// Not the owner, not an admin: the same 404 as a missing token.
	resp := h.send(t, http.MethodDelete, "/api/v1/tokens/"+spareID, "", "Authorization", "Bearer "+malloryToken)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)
	resp = h.send(t, http.MethodDelete, "/api/v1/tokens/t-zzzzzzzzzz", "", "Authorization", "Bearer "+malloryToken)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, http.StatusOK, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+spare).StatusCode, "still works")

	// The owner revokes it.
	resp = h.send(t, http.MethodDelete, "/api/v1/tokens/"+spareID, "", "Authorization", "Bearer "+bobToken)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+spare).StatusCode)

	evs := h.events(t, store.EventAuthTokenRevoked)
	require.Len(t, evs, 1)
	require.Contains(t, evs[0].Message, `"spare"`)
	require.Contains(t, evs[0].Message, "of local:bob revoked")
	require.Equal(t, "local:bob", evs[0].Actor)
	require.Equal(t, "127.0.0.1", evs[0].IP)

	// An admin revokes anyone's.
	resp = h.do(t, http.MethodDelete, "/api/v1/tokens/"+cliID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, http.StatusUnauthorized, h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+bobToken).StatusCode)
	evs = h.events(t, store.EventAuthTokenRevoked)
	require.Len(t, evs, 2)
	require.Equal(t, "local:admin", evs[0].Actor)

	resp = h.do(t, http.MethodDelete, "/api/v1/tokens/"+cliID, "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "already gone")

	// Cookie callers need the CSRF Origin.
	malloryToks, err := h.st.ListAPITokens(ctx, mallory.ID)
	require.NoError(t, err)
	resp = h.send(t, http.MethodDelete, "/api/v1/tokens/"+malloryToks[0].ID, "", "Cookie", h.newSession(t, mallory.ID))
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodeCSRF, readAPIError(t, resp).Code)
}

func TestListAllTokens(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	bob := h.addUser(t, "bob", api.RoleViewer)
	h.newToken(t, bob.ID, "cli")
	_, _, err := h.auth.CreateAPIToken(ctx, authShellToken(bob.ID))
	require.NoError(t, err)

	resp := h.do(t, http.MethodGet, "/api/v1/admin/tokens", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	toks := decode[[]api.APIToken](t, resp)
	require.Len(t, toks, 2, "ephemeral tokens are not listed")
	owners := map[string]string{}
	for _, tok := range toks {
		owners[tok.Name] = tok.UserID
	}
	require.Equal(t, map[string]string{"cli": bob.ID, "test-admin": h.admin.ID}, owners)
}

// authShellToken describes an ephemeral web-shell token (doc 10 §9.4).
func authShellToken(userID string) auth.NewAPIToken {
	return auth.NewAPIToken{UserID: userID, Name: "shell", ExpiresIn: "1h", Ephemeral: true}
}
