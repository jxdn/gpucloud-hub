package auth

import (
	"context"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

func ptr[T any](v T) *T { return &v }

// An oversized username fails like any bad credential but charges only the
// IP's budget: it never becomes a (username, IP) limiter key.
func TestLoginOversizedUsernameIsNotALimiterKey(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.LoginsPerIP = 3 })
	ctx := context.Background()
	long := strings.Repeat("a", api.MaxUsernameLen+1)
	for i := range 3 {
		_, err := e.svc.LoginPassword(ctx, "", long+strings.Repeat("b", i), "whatever-password", LoginMeta{IP: "192.0.2.1"})
		require.ErrorIs(t, err, ErrInvalidCredentials)
	}
	for k := range e.svc.limiter.buckets {
		require.False(t, strings.HasPrefix(k, "user\x00"), "no per-user bucket: %q", k)
	}
	_, err := e.svc.LoginPassword(ctx, "", long, "whatever-password", LoginMeta{IP: "192.0.2.1"})
	var rl *RateLimitError
	require.ErrorAs(t, err, &rl, "the per-IP budget still applies")

	evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, evs, 3)
	require.LessOrEqual(t, len(evs[0].Message), 100, "the attempted name is truncated in the event")

	// Exactly MaxUsernameLen is an ordinary attempt.
	_, err = e.svc.LoginPassword(ctx, "", strings.Repeat("a", api.MaxUsernameLen), "whatever-password", LoginMeta{IP: "192.0.2.2"})
	require.ErrorIs(t, err, ErrInvalidCredentials)
}

func TestChangePasswordService(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	pw := testPassword()
	u := e.addUser(t, "alice", pw, api.RoleViewer)
	keep, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	drop, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	p, err := e.svc.AuthenticateRequest(reqWith(cookieHdr(keep)...))
	require.NoError(t, err)

	err = e.svc.ChangePassword(ctx, p, pw, "alice", "")
	var verr *api.ValidationError
	require.ErrorAs(t, err, &verr)
	require.Equal(t, "newPassword", verr.Fields[0].Field)
	require.ErrorIs(t, e.svc.ChangePassword(ctx, p, "", testPassword(), ""), ErrInvalidCredentials)

	next := testPassword()
	require.NoError(t, e.svc.ChangePassword(ctx, p, pw, next, "192.0.2.1"))
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(keep)...))
	require.NoError(t, err, "the current session stays")
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(drop)...))
	require.ErrorIs(t, err, ErrUnauthenticated, "others end")
	_, err = e.svc.LoginPassword(ctx, "", "alice", next, LoginMeta{})
	require.NoError(t, err)

	// A token principal keeps every session.
	again, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	tokP := &Principal{UserID: u.ID, Username: "alice", ProviderID: api.ProviderLocal, AuthMethod: MethodToken}
	require.NoError(t, e.svc.ChangePassword(ctx, tokP, next, testPassword(), ""))
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(again)...))
	require.ErrorIs(t, err, ErrUnauthenticated, "with no current session, all sessions end")

	dir := &Principal{UserID: "u-x", Username: "carol", ProviderID: "corp-ad", AuthMethod: MethodSession}
	require.ErrorIs(t, e.svc.ChangePassword(ctx, dir, "a", testPassword(), ""), ErrNotLocalUser)
	require.ErrorIs(t, e.svc.ChangePassword(ctx, nil, "a", testPassword(), ""), ErrUnauthenticated)
}

// The policy is checked before the attempt budget: retries while picking a
// new password don't lock the user out.
func TestChangePasswordPolicyDoesNotSpendBudget(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.LoginsPerUserIP = 1 })
	ctx := context.Background()
	pw := testPassword()
	u := e.addUser(t, "alice", pw, api.RoleViewer)
	p := &Principal{UserID: u.ID, Username: "alice", ProviderID: api.ProviderLocal, AuthMethod: MethodToken}
	for range 3 {
		var verr *api.ValidationError
		require.ErrorAs(t, e.svc.ChangePassword(ctx, p, pw, "short", ""), &verr)
	}
	require.NoError(t, e.svc.ChangePassword(ctx, p, pw, testPassword(), ""))
}

func TestUpdateUserCombined(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	e.addUser(t, "admin", testPassword(), api.RoleAdmin)
	bob := e.addUser(t, "bob", testPassword(), api.RoleViewer)

	got, err := e.svc.UpdateUser(ctx, bob.ID, api.UpdateUserRequest{Role: ptr(api.RoleAdmin), Disabled: ptr(true)}, "local:admin", "192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, api.RoleAdmin, got.Role)
	require.True(t, got.Disabled)
	for typ, n := range map[string]int{store.EventAuthRoleChanged: 1, store.EventAuthUserUpdated: 1} {
		evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: typ})
		require.NoError(t, err)
		require.Len(t, evs, n, typ)
		require.Equal(t, "192.0.2.1", evs[0].IP)
	}

	// A disabled admin doesn't count as an enabled one, so demoting it needs
	// no guard.
	got, err = e.svc.UpdateUser(ctx, bob.ID, api.UpdateUserRequest{Role: ptr(api.RoleViewer)}, "local:admin", "")
	require.NoError(t, err)
	require.Equal(t, api.RoleViewer, got.Role)

	_, err = e.svc.UpdateUser(ctx, "u-zzzzzzzzzz", api.UpdateUserRequest{Disabled: ptr(true)}, "", "")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateLocalUserService(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u, pw, err := e.svc.CreateLocalUser(ctx, api.CreateUserRequest{Username: "Bob", Role: api.RoleViewer}, "local:admin", "")
	require.NoError(t, err)
	require.Equal(t, "bob", u.Username)
	require.True(t, u.MustChangePassword)
	require.NoError(t, CheckPassword("bob", pw), "the generated password passes the policy")
	_, err = e.svc.LoginPassword(ctx, "", "bob", pw, LoginMeta{})
	require.NoError(t, err)

	_, _, err = e.svc.CreateLocalUser(ctx, api.CreateUserRequest{Username: "bob", Role: api.RoleViewer}, "", "")
	require.ErrorIs(t, err, store.ErrConflict)
	_, _, err = e.svc.CreateLocalUser(ctx, api.CreateUserRequest{Username: "carol", Role: api.RoleViewer, TemporaryPassword: "carol"}, "", "")
	var verr *api.ValidationError
	require.ErrorAs(t, err, &verr)
	require.Equal(t, "temporaryPassword", verr.Fields[0].Field)
}

// Without the local provider, password management is an internal error, not a panic.
func TestPasswordManagementNeedsLocalProvider(t *testing.T) {
	e := newEnv(t, cheapParams)
	svc, err := NewService(e.st, testOptions())
	require.NoError(t, err)
	ctx := context.Background()
	p := &Principal{UserID: "u-x", Username: "x", ProviderID: api.ProviderLocal}
	require.ErrorIs(t, svc.ChangePassword(ctx, p, "a", testPassword(), ""), errNoLocalProvider)
	_, _, err = svc.CreateLocalUser(ctx, api.CreateUserRequest{Username: "x", Role: api.RoleViewer}, "", "")
	require.ErrorIs(t, err, errNoLocalProvider)
	_, err = svc.ResetPassword(ctx, "u-x", "", "")
	require.ErrorIs(t, err, errNoLocalProvider)
}

func TestRevokeAPITokenService(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	tok, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli", Actor: "local:alice", IP: "192.0.2.1"})
	require.NoError(t, err)
	require.NoError(t, e.svc.RevokeAPIToken(ctx, tok.ID, "local:admin", "192.0.2.2"))
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	require.ErrorIs(t, e.svc.RevokeAPIToken(ctx, tok.ID, "", ""), store.ErrNotFound)

	evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthTokenRevoked})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	require.NotContains(t, evs[0].Message, secret)

	// Ephemeral tokens record no token_created event.
	_, _, err = e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "shell", Ephemeral: true})
	require.NoError(t, err)
	evs, err = e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthTokenCreated})
	require.NoError(t, err)
	require.Len(t, evs, 1)
}
