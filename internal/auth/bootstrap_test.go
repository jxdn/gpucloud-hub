package auth

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

var generatedLogRe = regexp.MustCompile(`bootstrap admin created: username=admin password=([A-Z2-7]{20}) \(change it on first login\)`)

func (e *env) admin(t *testing.T) store.User {
	t.Helper()
	u, err := e.st.GetUserByUsername(context.Background(), api.ProviderLocal, BootstrapUsername)
	require.NoError(t, err)
	return u
}

func (e *env) bootstrapEvents(t *testing.T) []api.Event {
	t.Helper()
	evs, err := e.st.ListEvents(context.Background(), store.EventFilter{Type: store.EventAuthBootstrapAdmin})
	require.NoError(t, err)
	return evs
}

func TestBootstrapGeneratedPassword(t *testing.T) {
	e := newEnv(t, DefaultParams()) // the real parameters, once
	ctx := context.Background()

	created, err := e.local.Bootstrap(ctx, "")
	require.NoError(t, err)
	require.True(t, created)

	u := e.admin(t)
	require.Equal(t, api.RoleAdmin, u.Role)
	require.True(t, u.MustChangePassword, "a generated password must be changed at first login")
	require.False(t, u.Disabled)
	require.Equal(t, u.ID, u.ExternalID)

	// Logged once, at WARN, in the exact format of doc 10 §4.2, and it works.
	logs := e.logs.String()
	m := generatedLogRe.FindAllStringSubmatch(logs, -1)
	require.Len(t, m, 1, logs)
	require.Contains(t, logs, "level=WARN")
	ok, _, err := e.hasher.Verify(u.PasswordHash, m[0][1])
	require.NoError(t, err)
	require.True(t, ok)
	_, err = e.local.Authenticate(ctx, "admin", m[0][1])
	require.NoError(t, err)

	evs := e.bootstrapEvents(t)
	require.Len(t, evs, 1)
	require.Equal(t, store.ActorSystem, evs[0].Actor)
	require.Equal(t, "bootstrap admin created: username=admin", evs[0].Message)
	require.NotContains(t, evs[0].Message, m[0][1])
}

func TestBootstrapIsIdempotent(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	_, err := e.local.Bootstrap(ctx, "")
	require.NoError(t, err)
	first := e.admin(t)

	for range 3 { // restarts, with and without the env password
		for _, envPW := range []string{"", testPassword()} {
			created, err := e.local.Bootstrap(ctx, envPW)
			require.NoError(t, err)
			require.False(t, created)
		}
	}
	again := e.admin(t)
	require.Equal(t, first.PasswordHash, again.PasswordHash, "an existing admin's password is never overwritten")
	require.True(t, again.MustChangePassword)
	require.Len(t, e.bootstrapEvents(t), 1)
	require.Len(t, generatedLogRe.FindAllString(e.logs.String(), -1), 1, "the password is logged only once")
	require.Contains(t, e.logs.String(), "HUB_BOOTSTRAP_ADMIN_PASSWORD is ignored")

	users, err := e.st.ListUsers(ctx)
	require.NoError(t, err)
	require.Len(t, users, 1)
}

func TestBootstrapEnvPassword(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	pw := testPassword()

	created, err := e.local.Bootstrap(ctx, pw)
	require.NoError(t, err)
	require.True(t, created)

	u := e.admin(t)
	require.False(t, u.MustChangePassword, "the operator chose it (doc 10 §4.2)")
	ok, _, err := e.hasher.Verify(u.PasswordHash, pw)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotContains(t, e.logs.String(), pw, "the env password is never logged")
	require.NotRegexp(t, generatedLogRe, e.logs.String())
	require.Contains(t, e.logs.String(), "bootstrap admin created with the password from HUB_BOOTSTRAP_ADMIN_PASSWORD")
	require.Len(t, e.bootstrapEvents(t), 1)
}

func TestBootstrapEnvPasswordMustPassPolicy(t *testing.T) {
	for name, pw := range map[string]string{
		"too short":   "short-pw",
		"common":      "Password1234",
		"is username": "admin", // also too short; the first problem is reported
		"too long":    strings.Repeat("x", 129),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, cheapParams)
			created, err := e.local.Bootstrap(context.Background(), pw)
			require.Error(t, err)
			require.False(t, created)
			require.Contains(t, err.Error(), "HUB_BOOTSTRAP_ADMIN_PASSWORD: password ")
			require.NotContains(t, err.Error(), pw)
			users, err := e.st.ListUsers(context.Background())
			require.NoError(t, err)
			require.Empty(t, users, "nothing is created")
		})
	}

	// Checked on every start, even when an admin already exists.
	e := newEnv(t, cheapParams)
	_, err := e.local.Bootstrap(context.Background(), "")
	require.NoError(t, err)
	_, err = e.local.Bootstrap(context.Background(), "Password1234")
	require.ErrorContains(t, err, "too common")
}

func TestBootstrapRespectsOtherAdmins(t *testing.T) {
	ctx := context.Background()

	t.Run("another enabled local admin", func(t *testing.T) {
		e := newEnv(t, cheapParams)
		e.addUser(t, "root", testPassword(), api.RoleAdmin)
		created, err := e.local.Bootstrap(ctx, "")
		require.NoError(t, err)
		require.False(t, created)
	})

	t.Run("only a directory admin", func(t *testing.T) {
		e := newEnv(t, cheapParams)
		_, err := e.st.CreateUser(ctx, store.NewUser{ID: "u-aaaaaaaaaa", ProviderID: "corp-ad", ExternalID: "g", Username: "admin", Role: api.RoleAdmin})
		require.NoError(t, err)
		created, err := e.local.Bootstrap(ctx, "")
		require.NoError(t, err)
		require.True(t, created, "the local break-glass admin must exist (doc 10 A8)")
	})

	t.Run("only a disabled local admin", func(t *testing.T) {
		e := newEnv(t, cheapParams)
		root := e.addUser(t, "root", testPassword(), api.RoleAdmin)
		require.NoError(t, e.st.SetUserDisabled(ctx, root.ID, true))
		created, err := e.local.Bootstrap(ctx, "")
		require.NoError(t, err)
		require.True(t, created)
	})

	t.Run("local user admin exists but is disabled", func(t *testing.T) {
		e := newEnv(t, cheapParams)
		old := e.addUser(t, "admin", testPassword(), api.RoleAdmin)
		require.NoError(t, e.st.SetUserDisabled(ctx, old.ID, true))
		created, err := e.local.Bootstrap(ctx, testPassword())
		require.ErrorContains(t, err, "will not overwrite it")
		require.False(t, created)
		after := e.admin(t)
		require.Equal(t, old.PasswordHash, after.PasswordHash)
		require.True(t, after.Disabled)
		require.Empty(t, e.bootstrapEvents(t), "rolled back")
	})
}
