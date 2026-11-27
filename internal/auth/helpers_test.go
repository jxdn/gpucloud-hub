package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// cheapParams keep tests fast (argon2 with the real parameters takes ~250 ms
// under -race). A few tests use DefaultParams on purpose.
var cheapParams = Params{MemoryKiB: 64, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

// logBuffer captures log output; safe for concurrent writes.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// testOptions are the hub defaults with no failed-login delay and a high rate limit.
func testOptions() Options {
	return Options{
		SessionIdleTimeout: 8 * time.Hour,
		SessionMaxAge:      24 * time.Hour,
		TokenDefaultTTL:    2160 * time.Hour,
		TokenMaxTTL:        8760 * time.Hour,
		LoginsPerUserIP:    1000,
		LoginsPerIP:        1000,
		FailDelay:          func(context.Context) {},
	}
}

type env struct {
	st     *store.Store
	hasher *Hasher
	local  *Local
	logs   *logBuffer
}

// clock is a manual clock for the store and the rate limiter.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newEnv(t *testing.T, p Params, storeOpts ...store.Option) *env {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir(), storeOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	logs := &logBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := NewHasher(p)
	return &env{st: st, hasher: h, local: NewLocal(st, h, log), logs: logs}
}

// testPassword returns a fresh password that passes the policy.
func testPassword() string { return "pw-" + rand.Text() }

// addUser creates a local user with this password ("" = no password).
func (e *env) addUser(t *testing.T, username, password string, role api.Role) store.User {
	t.Helper()
	var hash string
	if password != "" {
		var err error
		hash, err = e.hasher.Hash(password)
		require.NoError(t, err)
	}
	u, err := e.st.CreateUser(context.Background(), store.NewUser{
		ID: ids.NewUserID(), ProviderID: api.ProviderLocal, Username: username, Role: role, PasswordHash: hash,
	})
	require.NoError(t, err)
	return u
}

func (e *env) events(t *testing.T) []api.Event {
	t.Helper()
	evs, err := e.st.ListEvents(context.Background(), store.EventFilter{})
	require.NoError(t, err)
	return evs
}
