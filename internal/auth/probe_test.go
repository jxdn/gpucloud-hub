package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// ---------- rate limiter ----------

// Many goroutines hammering one (username, IP) get exactly the budget, no
// more (run with -race).
func TestLimiterConcurrentExactBudget(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, wait := l.Allow("alice", "192.0.2.1"); ok {
				allowed.Add(1)
			} else if wait < time.Second {
				t.Errorf("retryAfter %s is under a second", wait)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 5, allowed.Load())

	// Distinct usernames from one IP: exactly the IP budget.
	allowed.Store(0)
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := l.Allow(fmt.Sprintf("u%d", i), "198.51.100.9"); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 30, allowed.Load())
}

// A flood from many addresses can't grow the bucket map without bound: idle
// buckets go at the next sweep.
func TestLimiterMapIsSweptAfterFlood(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for i := range 5000 {
		l.Allow("x", fmt.Sprintf("2001:db8:%x::1", i)) // distinct /64s: IPv6 is keyed per /64
	}
	require.Len(t, l.buckets, 10000)
	c.Advance(time.Minute)
	l.Allow("y", "192.0.2.1")
	require.Len(t, l.buckets, 2, "only the newest pair is left")
}

// Retry-After is never zero and never more than a minute, and following it works.
func TestLimiterRetryAfterIsHonest(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for range 5 {
		ok, _ := l.Allow("alice", "192.0.2.1")
		require.True(t, ok)
	}
	for _, step := range []time.Duration{0, time.Second, 5 * time.Second, 5*time.Second + 999*time.Millisecond} { // 11.999 s in all
		c.Advance(step)
		ok, wait := l.Allow("alice", "192.0.2.1")
		require.False(t, ok)
		require.GreaterOrEqual(t, wait, time.Second)
		require.LessOrEqual(t, wait, time.Minute)
	}
	ok, wait := l.Allow("alice", "192.0.2.1")
	require.False(t, ok)
	c.Advance(wait)
	ok, _ = l.Allow("alice", "192.0.2.1")
	require.True(t, ok, "waiting Retry-After is enough")
}

// Concurrent wrong-password logins through the Service: exactly 5 are
// checked (and delayed, and recorded); the rest are rate limited.
func TestLoginRateLimitConcurrent(t *testing.T) {
	var delays atomic.Int32
	e := newClockEnv(t, func(o *Options) {
		o.LoginsPerUserIP, o.LoginsPerIP = 5, 30
		o.FailDelay = func(context.Context) { delays.Add(1) }
	})
	e.addUser(t, "alice", testPassword(), api.RoleViewer)
	var limited, invalid atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.LoginPassword(context.Background(), "local", "alice", "wrong-password-xyz", LoginMeta{IP: "198.51.100.3"})
			var rl *RateLimitError
			switch {
			case errors.As(err, &rl):
				limited.Add(1)
			case errors.Is(err, ErrInvalidCredentials):
				invalid.Add(1)
			default:
				t.Errorf("unexpected error %v", err)
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 5, invalid.Load())
	require.EqualValues(t, 35, limited.Load())
	require.EqualValues(t, 5, delays.Load())
	failed, err := e.st.ListEvents(context.Background(), store.EventFilter{Type: store.EventAuthLoginFailed})
	require.NoError(t, err)
	require.Len(t, failed, 5)
}

// Unknown providers and unknown users spend the same budget: the limit can't
// be dodged by varying them.
func TestLoginRateLimitCoversEveryFailureKind(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.LoginsPerUserIP, o.LoginsPerIP = 5, 30 })
	ctx := context.Background()
	meta := LoginMeta{IP: "198.51.100.4"}
	for range 5 {
		_, err := e.svc.LoginPassword(ctx, "nope", "ghost", "x", meta)
		require.ErrorIs(t, err, ErrInvalidCredentials)
	}
	_, err := e.svc.LoginPassword(ctx, "local", "ghost", "x", meta)
	var rl *RateLimitError
	require.ErrorAs(t, err, &rl, "the provider is not part of the key")
}

// ---------- expiry boundaries ----------

// The idle timeout ends a session at exactly last_seen_at + idle.
func TestSessionIdleBoundaryExact(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.SessionIdleTimeout = time.Hour })
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)

	e.clock.Advance(time.Hour - time.Microsecond)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err, "one microsecond before the idle timeout")

	id2, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	e.clock.Advance(time.Hour)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id2)...))
	require.ErrorIs(t, err, ErrUnauthenticated, "exactly at the idle timeout")
}

// The absolute timeout ends a session at exactly created_at + max age, even
// when the idle timeout is longer.
func TestSessionAbsoluteBoundaryExact(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.SessionIdleTimeout, o.SessionMaxAge = 48*time.Hour, 2*time.Hour })
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)
	e.clock.Advance(2*time.Hour - time.Microsecond)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.NoError(t, err)
	e.clock.Advance(time.Microsecond)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(id)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	require.Equal(t, 2*60*60, e.svc.SessionCookie(id).MaxAge, "cookie Max-Age is HUB_SESSION_MAX_AGE")
}

// A token stops working at exactly its expiry.
func TestTokenExpiryBoundaryExact(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	_, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli", ExpiresIn: "1h"})
	require.NoError(t, err)
	e.clock.Advance(time.Hour - time.Microsecond)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.NoError(t, err)
	e.clock.Advance(time.Microsecond)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
}

// A token without expiry (allowed by the hub) keeps working.
func TestNoExpiryTokenLasts(t *testing.T) {
	e := newClockEnv(t, func(o *Options) { o.TokenAllowNoExpiry = true })
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	_, secret, err := e.svc.CreateAPIToken(context.Background(), NewAPIToken{UserID: u.ID, Name: "forever", ExpiresIn: "0"})
	require.NoError(t, err)
	e.clock.Advance(10 * 8760 * time.Hour)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.NoError(t, err)
	for _, in := range []string{"0s", "0h", "0m"} {
		d, err := e.svc.ResolveTokenTTL(in)
		require.NoError(t, err, in)
		require.Zero(t, d, in)
	}
}

// ---------- tokens and sessions of disabled or deleted users ----------

// SetUserDisabled kills sessions; tokens stay rejected while disabled; a
// deleted user's token row is gone (cascade).
func TestCredentialsOfDisabledAndDeletedUsers(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	e.addUser(t, "admin", testPassword(), api.RoleAdmin)
	u := e.addUser(t, "bob", testPassword(), api.RoleOperator)
	tok, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli"})
	require.NoError(t, err)
	sid, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
	require.NoError(t, err)

	_, err = e.svc.SetUserDisabled(ctx, u.ID, true, "local:admin", "")
	require.NoError(t, err)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(sid)...))
	require.ErrorIs(t, err, ErrUnauthenticated)
	got, err := e.st.GetAPIToken(ctx, tok.ID)
	require.NoError(t, err)
	require.Nil(t, got.LastUsedAt, "a rejected token is not recorded as used")

	require.NoError(t, e.st.DeleteUser(ctx, u.ID))
	_, err = e.st.GetAPIToken(ctx, tok.ID)
	require.ErrorIs(t, err, store.ErrNotFound, "tokens cascade with the user")
}

// ---------- session fixation and secret shape ----------

// Every session gets a fresh, unpredictable ID; nothing a client sends is reused.
func TestSessionIDsAreFreshAndHashedOnly(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	seen := map[string]bool{}
	for range 200 {
		id, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{})
		require.NoError(t, err)
		require.False(t, seen[id])
		seen[id] = true
		require.Len(t, id, 43)
		_, err = e.st.GetSession(ctx, id, time.Hour)
		require.ErrorIs(t, err, store.ErrNotFound, "the raw ID is never a key")
	}
}

func TestAPITokenSecretAlphabetAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	counts := map[rune]int{}
	for range 2000 {
		s, prefix := NewAPITokenSecret()
		require.True(t, looksLikeAPIToken(s), s)
		require.Equal(t, s[len(APITokenPrefix):len(APITokenPrefix)+12], prefix)
		require.False(t, seen[s])
		seen[s] = true
		for _, r := range s[len(APITokenPrefix):] {
			counts[r]++
		}
	}
	require.Len(t, counts, 62, "every base62 character shows up")
	for r, n := range counts { // expected 80000/62 = 1290 each
		require.Greater(t, n, 1000, "%q is rare: biased alphabet?", r)
		require.Less(t, n, 1600, "%q is common: biased alphabet?", r)
	}

	for _, bad := range []string{
		APITokenPrefix + strings.Repeat("A", 39),
		APITokenPrefix + strings.Repeat("A", 41),
		APITokenPrefix + strings.Repeat("A", 39) + "-",
		APITokenPrefix + strings.Repeat("A", 39) + "é",
		"HUB_PAT_" + strings.Repeat("A", 40),
		strings.Repeat("A", 48),
	} {
		require.False(t, looksLikeAPIToken(bad), bad)
	}
	for _, bad := range []string{strings.Repeat("A", 42), strings.Repeat("A", 44), strings.Repeat("+", 43), strings.Repeat("=", 43)} {
		require.False(t, looksLikeSessionID(bad), bad)
	}
}

// ---------- password hash parsing bounds ----------

// A corrupt stored hash with absurd parameters is refused before argon2
// runs, so it can't make the hub allocate or spin.
func TestDecodeHashRejectsHugeParamsWithoutWork(t *testing.T) {
	h := NewHasher(cheapParams)
	good, err := h.Hash("whatever")
	require.NoError(t, err)
	parts := strings.Split(good, "$")
	salt, key := parts[4], parts[5]
	mk := func(params string) string { return "$argon2id$v=19$" + params + "$" + salt + "$" + key }
	long := b64.EncodeToString(make([]byte, 65))

	for name, enc := range map[string]string{
		"memory just over the cap": mk("m=2097153,t=1,p=1"),
		"memory overflows uint32":  mk("m=4294967296,t=1,p=1"),
		"memory max uint32":        mk("m=4294967295,t=1,p=1"),
		"negative memory":          mk("m=-1,t=1,p=1"),
		"time just over the cap":   mk("m=64,t=65,p=1"),
		"time overflows uint32":    mk("m=64,t=99999999999,p=1"),
		"threads overflow uint8":   mk("m=64,t=1,p=256"),
		"threads 255, memory low":  mk("m=64,t=1,p=255"),
		"memory below 8*threads":   mk("m=15,t=1,p=2"),
		"plus sign":                mk("m=+64,t=1,p=1"),
		"leading zeros":            mk("m=064,t=1,p=1"),
		"salt too long":            "$argon2id$v=19$m=64,t=1,p=1$" + long + "$" + key,
		"key too long":             "$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + long,
		"salt too short":           "$argon2id$v=19$m=64,t=1,p=1$" + b64.EncodeToString(make([]byte, 7)) + "$" + key,
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			ok, rehash, err := h.Verify(enc, "whatever")
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, ErrMalformedHash)
			require.False(t, ok)
			require.False(t, rehash)
			require.Less(t, elapsed, 100*time.Millisecond)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "no argon2 memory was allocated")
		})
	}
}

// A user whose stored hash is corrupt can't log in, and the log names the
// user ID, never the hash or the password.
func TestCorruptHashLoginLogsNoSecrets(t *testing.T) {
	e := newClockEnv(t)
	ctx := context.Background()
	u := e.addUser(t, "alice", "", api.RoleViewer)
	corrupt := "$argon2id$v=19$m=4294967295,t=1,p=1$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5"
	require.NoError(t, e.st.SetUserPassword(ctx, u.ID, corrupt, false))
	pw := testPassword()
	_, err := e.svc.LoginPassword(ctx, "local", "alice", pw, LoginMeta{IP: "192.0.2.1"})
	require.ErrorIs(t, err, ErrInvalidCredentials)
	logs := e.logs.String()
	require.Contains(t, logs, u.ID)
	require.NotContains(t, logs, pw)
	require.NotContains(t, logs, "c2FsdHNhbHRzYWx0")
}

// ---------- secrets never logged ----------

// The whole AUTH-03 flow, with debug logging on: no password, session ID,
// token secret, or their hashes ever reach the log (doc 10 §16).
func TestAuthFlowLogsNoSecrets(t *testing.T) {
	svcLogs := &logBuffer{}
	e := newClockEnv(t, func(o *Options) {
		o.LoginsPerUserIP = 3
		o.Log = slog.New(slog.NewTextHandler(svcLogs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	ctx := context.Background()
	pw := testPassword()
	u := e.addUser(t, "alice", pw, api.RoleAdmin)
	e.addUser(t, "admin2", testPassword(), api.RoleAdmin)

	_, err := e.svc.LoginPassword(ctx, "local", "alice", pw, LoginMeta{IP: "192.0.2.1"})
	require.NoError(t, err)
	_, err = e.svc.LoginPassword(ctx, "local", "alice", "wrong-"+pw, LoginMeta{IP: "192.0.2.1"})
	require.ErrorIs(t, err, ErrInvalidCredentials)
	_, err = e.svc.LoginPassword(ctx, "local", "ghost", pw, LoginMeta{IP: "192.0.2.1"})
	require.ErrorIs(t, err, ErrInvalidCredentials)
	for range 4 {
		_, _ = e.svc.LoginPassword(ctx, "local", "alice", "wrong-"+pw, LoginMeta{IP: "192.0.2.1"})
	}
	sid, err := e.svc.CreateSession(ctx, u.ID, LoginMeta{IP: "192.0.2.1"})
	require.NoError(t, err)
	_, secret, err := e.svc.CreateAPIToken(ctx, NewAPIToken{UserID: u.ID, Name: "cli"})
	require.NoError(t, err)
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(sid)...))
	require.NoError(t, err)
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.NoError(t, err)
	p, err := e.svc.AuthenticateRequest(reqWith(cookieHdr(sid)...))
	require.NoError(t, err)
	require.NoError(t, e.svc.Logout(ctx, p, "192.0.2.1"))
	_, err = e.svc.SetUserDisabled(ctx, u.ID, true, "local:admin2", "192.0.2.1")
	require.NoError(t, err)
	e.clock.Advance(25 * time.Hour)
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.svc.RunSessionCleanup(cctx, time.Millisecond); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	// Errors from a closed store must not carry credentials either.
	require.NoError(t, e.st.Close())
	_, err = e.svc.AuthenticateRequest(reqWith(cookieHdr(sid)...))
	require.Error(t, err)
	errText := err.Error()
	_, err = e.svc.AuthenticateRequest(reqWith(bearerHdr(secret)...))
	require.Error(t, err)
	errText += err.Error()

	logs := e.logs.String() + svcLogs.String()
	for _, s := range []string{pw, "wrong-" + pw, sid, HashSecret(sid), secret, HashSecret(secret)} {
		require.NotContains(t, logs, s)
		require.NotContains(t, errText, s)
	}
}

// ---------- bootstrap ----------

// An enabled local user called "admin" without the admin role, and no other
// enabled local admin: the hub refuses to start rather than overwrite it.
func TestBootstrapRefusesNonAdminAdminRow(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, cheapParams)
	old := e.addUser(t, "admin", testPassword(), api.RoleViewer)
	created, err := e.local.Bootstrap(ctx, testPassword())
	require.ErrorContains(t, err, "will not overwrite it")
	require.False(t, created)
	after := e.admin(t)
	require.Equal(t, old.PasswordHash, after.PasswordHash)
	require.Equal(t, api.RoleViewer, after.Role)
	require.Empty(t, e.bootstrapEvents(t))

	// Generated-password path: refused too, and the password that was never
	// used is never logged.
	created, err = e.local.Bootstrap(ctx, "")
	require.Error(t, err)
	require.False(t, created)
	require.NotRegexp(t, generatedLogRe, e.logs.String())
}
