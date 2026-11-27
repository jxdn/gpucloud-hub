package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"log/slog"
	"sync"
	"testing"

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

type env struct {
	st     *store.Store
	hasher *Hasher
	local  *Local
	logs   *logBuffer
}

func newEnv(t *testing.T, p Params) *env {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir())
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
