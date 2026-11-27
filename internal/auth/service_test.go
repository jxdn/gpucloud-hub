package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeProvider is a password provider with canned answers.
type fakeProvider struct {
	id  string
	idt *Identity
	err error
}

func (f *fakeProvider) ID() string          { return f.id }
func (f *fakeProvider) Type() string        { return "ldap" }
func (f *fakeProvider) DisplayName() string { return "Fake " + f.id }
func (f *fakeProvider) Authenticate(context.Context, string, string) (*Identity, error) {
	return f.idt, f.err
}

// nameOnly is a Provider that can't check passwords (like a future OIDC provider).
type nameOnly struct{ id string }

func (n nameOnly) ID() string          { return n.id }
func (n nameOnly) Type() string        { return "oidc" }
func (n nameOnly) DisplayName() string { return n.id }

func newService(t *testing.T, e *env, extra ...Provider) *Service {
	t.Helper()
	s, err := NewService(e.st, testOptions(), append([]Provider{e.local}, extra...)...)
	require.NoError(t, err)
	return s
}

var meta = LoginMeta{IP: "192.0.2.44", UserAgent: "test"}

func TestServiceProviders(t *testing.T) {
	e := newEnv(t, cheapParams)
	s := newService(t, e, &fakeProvider{id: "corp-ad"})
	require.Equal(t, []api.ProviderInfo{
		{ID: "local", Type: "local", DisplayName: "Local account"},
		{ID: "corp-ad", Type: "ldap", DisplayName: "Fake corp-ad"},
	}, s.Providers())

	_, err := NewService(e.st, testOptions(), e.local, e.local)
	require.ErrorContains(t, err, `duplicate provider id "local"`)
}

func TestLoginSucceeds(t *testing.T) {
	e := newEnv(t, cheapParams)
	s := newService(t, e)
	ctx := context.Background()
	pw := testPassword()
	alice := e.addUser(t, "alice", pw, api.RoleOperator)
	require.NoError(t, e.st.SetUserPassword(ctx, alice.ID, alice.PasswordHash, true))

	for _, provider := range []string{"local", ""} { // empty = local
		u, err := s.LoginPassword(ctx, provider, "Alice", pw, meta)
		require.NoError(t, err)
		require.Equal(t, alice.ID, u.ID)
		require.Equal(t, api.RoleOperator, u.Role)
		require.NotNil(t, u.LastLoginAt, "last_login_at is recorded")
		require.True(t, u.MustChangePassword, "login still works; AUTH-03 limits what the session can do")
	}

	evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginSucceeded})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "192.0.2.44", evs[0].IP)
}

// Unknown user, wrong password, empty password and unknown provider are all
// the same invalid_credentials (doc 10 §3.2). A disabled user gets
// account_disabled, but only with the right password.
func TestLoginFailuresLookTheSame(t *testing.T) {
	e := newEnv(t, cheapParams)
	s := newService(t, e, nameOnly{id: "sso"})
	ctx := context.Background()
	pw := testPassword()
	e.addUser(t, "alice", pw, api.RoleViewer)
	bob := e.addUser(t, "bob", pw, api.RoleAdmin)
	require.NoError(t, e.st.SetUserDisabled(ctx, bob.ID, true))

	tests := []struct {
		name     string
		provider string
		username string
		password string
		want     error
	}{
		{"unknown user", "local", "mallory", pw, ErrInvalidCredentials},
		{"wrong password", "local", "alice", pw + "x", ErrInvalidCredentials},
		{"empty password", "local", "alice", "", ErrInvalidCredentials},
		{"unknown provider", "corp-ad", "alice", pw, ErrInvalidCredentials},
		{"provider without passwords", "sso", "alice", pw, ErrInvalidCredentials},
		{"disabled user, wrong password", "local", "bob", pw + "x", ErrInvalidCredentials},
		{"disabled user, right password", "local", "bob", pw, ErrAccountDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := s.LoginPassword(ctx, tt.provider, tt.username, tt.password, meta)
			require.Nil(t, u)
			require.Equal(t, tt.want, err, "the sentinel itself, so every case reads the same")
		})
	}

	failed, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, failed, 6)
	require.Equal(t, "login failed for local:mallory", failed[len(failed)-1].Message)
	require.Empty(t, failed[0].Actor, "a failed attempt has no actor")
	require.Equal(t, "192.0.2.44", failed[0].IP)

	denied, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginDenied})
	require.NoError(t, err)
	require.Len(t, denied, 1)
	require.Equal(t, "local:bob", denied[0].Actor)

	got, err := e.st.GetUser(ctx, bob.ID)
	require.NoError(t, err)
	require.Nil(t, got.LastLoginAt, "a denied login is not a login")
}

func TestLoginEventTextIsSanitised(t *testing.T) {
	e := newEnv(t, cheapParams)
	s := newService(t, e)
	ctx := context.Background()
	long := strings.Repeat("x", 200)
	_, err := s.LoginPassword(ctx, "local", "eve\nlevel=ERROR forged", testPassword(), meta)
	require.ErrorIs(t, err, ErrInvalidCredentials)
	_, err = s.LoginPassword(ctx, "local", long, testPassword(), meta)
	require.ErrorIs(t, err, ErrInvalidCredentials)

	evs := e.events(t)
	require.Equal(t, "login failed for local:"+strings.Repeat("x", 64)+"...", evs[0].Message)
	require.Equal(t, "login failed for local:eve?level=error forged", evs[1].Message)
}

func TestLoginOtherProviderOutcomes(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	internal := errors.New("boom")
	down := &fakeProvider{id: "down", err: ErrProviderDown}
	broken := &fakeProvider{id: "broken", err: internal}
	ghost := &fakeProvider{id: "ghost", idt: &Identity{ProviderID: "ghost", ExternalID: "nobody"}}
	s := newService(t, e, down, broken, ghost)

	_, err := s.LoginPassword(ctx, "down", "alice", "x", meta)
	require.Equal(t, ErrProviderDown, err)

	_, err = s.LoginPassword(ctx, "broken", "alice", "x", meta)
	require.ErrorIs(t, err, internal)
	require.NotErrorIs(t, err, ErrInvalidCredentials)

	_, err = s.LoginPassword(ctx, "ghost", "alice", "x", meta)
	require.Equal(t, ErrInvalidCredentials, err, "authenticated, but no user row (until AUTH-07 upserts)")

	failed, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, failed, 2, "no event for internal errors")
}

// Doc 10 §16: passwords never reach logs or events during the auth flows.
func TestNoPasswordsInLogsOrEvents(t *testing.T) {
	e := newEnv(t, cheapParams)
	s := newService(t, e)
	ctx := context.Background()
	envPW := testPassword()
	_, err := e.local.Bootstrap(ctx, envPW)
	require.NoError(t, err)

	pw := testPassword()
	wrong := testPassword()
	alice := e.addUser(t, "alice", pw, api.RoleViewer)
	_, err = s.LoginPassword(ctx, "local", "admin", envPW, meta)
	require.NoError(t, err)
	_, err = s.LoginPassword(ctx, "local", "alice", pw, meta)
	require.NoError(t, err)
	_, err = s.LoginPassword(ctx, "local", "alice", wrong, meta)
	require.ErrorIs(t, err, ErrInvalidCredentials)
	require.NoError(t, e.st.SetUserDisabled(ctx, alice.ID, true))
	_, err = s.LoginPassword(ctx, "local", "alice", pw, meta)
	require.ErrorIs(t, err, ErrAccountDisabled)

	var all strings.Builder
	all.WriteString(e.logs.String())
	for _, ev := range e.events(t) {
		all.WriteString(ev.Message + ev.Actor + ev.IP + "\n")
	}
	for _, secret := range []string{envPW, pw, wrong} {
		require.NotContains(t, all.String(), secret)
	}
}
