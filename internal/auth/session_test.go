package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// clockEnv is an env whose store and service share a manual clock.
type clockEnv struct {
	*env
	clock *clock
	svc   *Service
}

func newClockEnv(t *testing.T, mutate ...func(*Options)) *clockEnv {
	t.Helper()
	c := newClock()
	e := newEnv(t, cheapParams, store.WithClock(c.Now))
	opts := testOptions()
	opts.Now = c.Now
	for _, m := range mutate {
		m(&opts)
	}
	svc, err := NewService(e.st, opts, e.local)
	require.NoError(t, err)
	return &clockEnv{env: e, clock: c, svc: svc}
}

func reqWith(hdr ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/clusters", nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Add(hdr[i], hdr[i+1])
	}
	return r
}

func cookieHdr(id string) []string { return []string{"Cookie", SessionCookieName + "=" + id} }
func bearerHdr(s string) []string  { return []string{"Authorization", "Bearer " + s} }

func TestAuthenticateSession(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleOperator)

	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{IP: "192.0.2.5", UserAgent: "ua"})
	require.NoError(t, err)
	require.True(t, looksLikeSessionID(id))

	p, err := e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	require.Equal(t, &Principal{
		UserID: u.ID, Username: "alice", ProviderID: "local", Role: api.RoleOperator,
		AuthMethod: MethodSession, SessionIDHash: HashSecret(id),
	}, p)
	require.Equal(t, "local:alice", p.Actor())

	// Only the hash is stored.
	sess, err := e.st.GetSession(ctx, HashSecret(id), time.Hour)
	require.NoError(t, err)
	require.Equal(t, "192.0.2.5", sess.IP)
	require.Equal(t, e.clock.Now().Add(24*time.Hour), sess.ExpiresAt)
	_, err = e.st.GetSession(ctx, id, time.Hour)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Each login gets a new ID (no fixation).
	id2, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	require.NotEqual(t, id, id2)

	// The role is read on every request.
	require.NoError(t, e.st.SetUserRole(ctx, u.ID, api.RoleViewer))
	p, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	require.Equal(t, api.RoleViewer, p.Role)
}

func TestSessionIdleExpiryAndTouch(t *testing.T) {
	e := newClockEnv(t) // idle 8h, max age 24h
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	lastSeen := func() time.Time {
		s, err := e.st.GetSession(ctx, HashSecret(id), 100*time.Hour)
		require.NoError(t, err)
		return s.LastSeenAt
	}
	start := e.clock.Now()

	// Requests within a minute don't write; after a minute they do.
	e.clock.Advance(30 * time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	require.Equal(t, start, lastSeen(), "throttled: at most one write per minute")
	e.clock.Advance(30 * time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	require.Equal(t, start.Add(time.Minute), lastSeen())

	// Activity slides the idle timeout...
	e.clock.Advance(8*time.Hour - time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err, "used just before the idle timeout")

	// ...and 8 h without a request ends the session.
	e.clock.Advance(8 * time.Hour)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
}

func TestSessionAbsoluteExpiry(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)

	for range 23 { // active every hour for a day
		e.clock.Advance(time.Hour)
		_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
		require.NoError(t, err)
	}
	e.clock.Advance(time.Hour - time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	e.clock.Advance(time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.ErrorIs(t, err, ErrUnauthenticated, "24 h after login, however active")
}

func TestAuthenticateToken(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleAdmin)

	tok, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli", ExpiresIn: "720h"})
	require.NoError(t, err)
	require.True(t, looksLikeAPIToken(secret))
	require.Equal(t, secret[8:20], tok.Prefix)
	require.Equal(t, HashSecret(secret), tok.TokenHash)
	require.Equal(t, e.clock.Now().Add(720*time.Hour), *tok.ExpiresAt)

	p, err := e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.NoError(t, err)
	require.Equal(t, &Principal{
		UserID: u.ID, Username: "alice", ProviderID: "local", Role: api.RoleAdmin,
		AuthMethod: MethodToken, TokenID: tok.ID,
	}, p)
	got, err := e.st.GetAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.Equal(t, e.clock.Now(), *got.LastUsedAt, "first use recorded")

	e.clock.Advance(30 * time.Second)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.NoError(t, err)
	got, err = e.st.GetAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.Equal(t, e.clock.Now().Add(-30*time.Second), *got.LastUsedAt, "throttled")

	// Expiry.
	e.clock.Advance(720 * time.Hour)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)

	// Duplicate names are a store conflict.
	_, _, err = e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli"})
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestAuthenticateRejects(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	_, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli"})
	require.NoError(t, err)
	sid, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)

	for name, hdr := range map[string][]string{
		"nothing":                 nil,
		"empty bearer":            {"Authorization", "Bearer "},
		"bearer without space":    {"Authorization", "Bearer" + secret},
		"basic":                   {"Authorization", "Basic " + secret},
		"bad bearer, good cookie": append([]string{"Authorization", "Bearer x"}, cookieHdr(sid)...),
		"unknown token":           bearerHdr("hub_pat_" + "0123456789012345678901234567890123456789"),
		"unknown session":         cookieHdr(NewSessionID()),
		"empty cookie":            cookieHdr(""),
		"other cookie":            {"Cookie", "session=" + sid},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := e.svc.AuthenticateRequest(reqWith(hdr...))
			require.ErrorIs(t, err, ErrUnauthenticated)
			require.Nil(t, p)
		})
	}

	// Disabled behind the service's back (no DisableUser): both are refused,
	// and the session is dropped on sight.
	require.NoError(t, e.st.SetUserDisabled(ctx, u.ID, true))
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(sid)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	_, err = e.st.GetSession(ctx, HashSecret(sid), time.Hour)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Deleted user: their credentials are gone with them.
	require.NoError(t, e.st.DeleteUser(ctx, u.ID))
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)

	// A broken store is an internal error, not a 401.
	require.NoError(t, e.st.Close())
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnauthenticated)
}

func TestResolveTokenTTL(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.TokenMaxTTL = 4380 * time.Hour })
	allow := newClockEnv(t, func(o *Options) { o.TokenAllowNoExpiry = true })
	tests := []struct {
		svc     *Service
		in      string
		want    time.Duration
		wantErr string
	}{
		{e.svc, "", 2160 * time.Hour, ""},
		{e.svc, "720h", 720 * time.Hour, ""},
		{e.svc, "4380h", 4380 * time.Hour, ""},
		{e.svc, "4381h", 0, "at most 4380h0m0s"},
		{e.svc, "0", 0, "not allowed on this hub"},
		{allow.svc, "0", 0, ""},
		{e.svc, "-1h", 0, "must not be negative"},
		{e.svc, "30d", 0, "not a valid duration"},
	}
	for _, tt := range tests {
		got, err := tt.svc.ResolveTokenTTL(tt.in)
		if tt.wantErr == "" {
			require.NoError(t, err, tt.in)
			require.Equal(t, tt.want, got, tt.in)
			continue
		}
		var ve *api.ValidationError
		require.ErrorAs(t, err, &ve, tt.in)
		require.Equal(t, "expiresIn", ve.Fields[0].Field)
		require.Contains(t, err.Error(), tt.wantErr)
	}

	// No expiry when allowed; ephemeral tokens are hidden from listings.
	ctx := context.Background()
	u := allow.addUser(t, "alice", "", api.RoleViewer)
	tok, _, err := allow.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "forever", ExpiresIn: "0"})
	require.NoError(t, err)
	require.Nil(t, tok.ExpiresAt)
	_, _, err = allow.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "web-shell-x", ExpiresIn: "1h", Ephemeral: true})
	require.NoError(t, err)
	list, err := allow.st.ListAPITokens(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
}

func TestLoginRateLimitAndDelay(t *testing.T) {
	delays := 0
	e := newClockEnv(t, func(o *Options) {
		o.LoginsPerUserIP, o.LoginsPerIP = 5, 30
		o.FailDelay = func(context.Context) { delays++ }
	})
	ctx := context.Background()
	pw := testPassword()
	e.addUser(t, "alice", pw, api.RoleViewer)
	meta := LoginMeta{IP: "198.51.100.3"}

	_, err := e.svc.LoginPassword(ctx, "local", "alice", pw, meta)
	require.NoError(t, err)
	require.Equal(t, 0, delays, "no delay on success")

	for range 4 {
		_, err = e.svc.LoginPassword(ctx, "local", "ALICE", "wrong-"+pw, meta)
		require.ErrorIs(t, err, ErrInvalidCredentials)
	}
	require.Equal(t, 4, delays, "one delay per failed login")

	// The sixth attempt in a minute is refused before the password is checked,
	// even with the right password; usernames are normalised for the limit.
	_, err = e.svc.LoginPassword(ctx, "local", " Alice", pw, meta)
	var rl *RateLimitError
	require.ErrorAs(t, err, &rl)
	require.Equal(t, 12*time.Second, rl.RetryAfter)
	require.Equal(t, 4, delays, "no delay for a refused attempt")
	failed, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, failed, 4, "a rate-limited attempt is not checked, so not recorded")

	e.clock.Advance(12 * time.Second)
	_, err = e.svc.LoginPassword(ctx, "local", "alice", pw, meta)
	require.NoError(t, err, "a token came back")
}

func TestRandomFailDelay(t *testing.T) {
	start := time.Now()
	randomFailDelay(context.Background())
	d := time.Since(start)
	require.GreaterOrEqual(t, d, 200*time.Millisecond)
	require.Less(t, d, 2*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	randomFailDelay(ctx)
	require.Less(t, time.Since(start), 100*time.Millisecond, "a gone client doesn't hold the handler")
}

func TestLogout(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	p, err := e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)

	require.NoError(t, e.svc.Logout(ctx, p, "192.0.2.9"))
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	require.NoError(t, e.svc.Logout(ctx, p, "192.0.2.9"), "logging out twice is fine")

	evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthLogout})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, "local:alice", evs[0].Actor)
	require.Equal(t, "192.0.2.9", evs[0].IP)

	require.ErrorIs(t, e.svc.Logout(ctx, &Principal{AuthMethod: MethodToken}, ""), ErrUnauthenticated)
	require.ErrorIs(t, e.svc.Logout(ctx, nil, ""), ErrUnauthenticated)
}

func TestSetUserDisabled(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	admin := e.addUser(t, "admin", testPassword(), api.RoleAdmin)
	op := e.addUser(t, "op", testPassword(), api.RoleOperator)
	for range 2 {
		_, err := e.svc.CreateSession(ctx, op.ID, LoginMeta{})
		require.NoError(t, err)
	}
	keep, err := e.svc.CreateSession(ctx, admin.ID, LoginMeta{})
	require.NoError(t, err)

	got, err := e.svc.SetUserDisabled(ctx, op.ID, true, "local:admin", "192.0.2.1")
	require.NoError(t, err)
	require.True(t, got.Disabled)
	n, err := e.st.DeleteUserSessions(ctx, op.ID, "")
	require.NoError(t, err)
	require.Zero(t, n, "all of their sessions were already deleted")
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(keep)...))
	require.NoError(t, err, "other users keep theirs")

	got, err = e.svc.SetUserDisabled(ctx, op.ID, false, "local:admin", "192.0.2.1")
	require.NoError(t, err)
	require.False(t, got.Disabled)

	evs, err := e.st.ListEvents(ctx, store.EventFilter{Type: store.EventAuthUserUpdated})
	require.NoError(t, err)
	require.Len(t, evs, 2)
	require.Equal(t, "user local:op enabled", evs[0].Message)
	require.Equal(t, "user local:op disabled", evs[1].Message)
	require.Equal(t, "local:admin", evs[1].Actor)

	// The last enabled local admin can't be disabled.
	_, err = e.svc.SetUserDisabled(ctx, admin.ID, true, "local:admin", "")
	require.ErrorIs(t, err, ErrLastAdmin)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(keep)...))
	require.NoError(t, err, "refused: nothing changed")
	e.addUser(t, "admin2", testPassword(), api.RoleAdmin)
	_, err = e.svc.SetUserDisabled(ctx, admin.ID, true, "local:admin2", "")
	require.NoError(t, err, "fine once another admin exists")

	_, err = e.svc.SetUserDisabled(ctx, "u-zzzzzzzzzz", true, "", "")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestRunSessionCleanup(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	var stale []string
	for range 3 {
		id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
		require.NoError(t, err)
		stale = append(stale, HashSecret(id))
	}
	e.clock.Advance(9 * time.Hour) // past the 8 h idle timeout
	fresh, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)

	// Rows still present? Read with a huge idle timeout, which ignores idleness.
	present := func() int {
		n := 0
		for _, h := range stale {
			if _, err := e.st.GetSession(ctx, h, 1000*time.Hour); err == nil {
				n++
			}
		}
		return n
	}
	require.Equal(t, 3, present())

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.svc.RunSessionCleanup(runCtx, 5*time.Millisecond); close(done) }()
	require.Eventually(t, func() bool { return present() == 0 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(fresh)...))
	require.NoError(t, err)
}

func TestProvidersAndOptions(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.HideLocalLogin = true })
	require.Empty(t, e.svc.Providers(), "hidden from the login page...")
	pw := testPassword()
	e.addUser(t, "admin", pw, api.RoleAdmin)
	_, err := e.svc.LoginPassword(context.Background(), "local", "admin", pw, LoginMeta{})
	require.NoError(t, err, "...but local login still works (break-glass)")

	_, err = NewService(e.st, Options{})
	require.ErrorContains(t, err, "must be positive")

	cfg, err := config.Load(func(string) string { return "" }, false)
	require.NoError(t, err)
	o := OptionsFromConfig(cfg, nil)
	require.Equal(t, 8*time.Hour, o.SessionIdleTimeout)
	require.Equal(t, 24*time.Hour, o.SessionMaxAge)
	require.Equal(t, 2160*time.Hour, o.TokenDefaultTTL)
	require.Equal(t, 8760*time.Hour, o.TokenMaxTTL)
	require.False(t, o.TokenAllowNoExpiry)
	require.False(t, o.HideLocalLogin)
}
