package auth

import (
	"context"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func TestLocalProviderInfo(t *testing.T) {
	e := newEnv(t, cheapParams)
	require.Equal(t, "local", e.local.ID())
	require.Equal(t, "local", e.local.Type())
	require.Equal(t, "Local account", e.local.DisplayName())
}

func TestLocalAuthenticate(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	pw := testPassword()
	u := e.addUser(t, "alice", pw, api.RoleOperator)

	id, err := e.local.Authenticate(ctx, "alice", pw)
	require.NoError(t, err)
	require.Equal(t, &Identity{ProviderID: "local", ExternalID: u.ID, Username: "alice"}, id)

	id, err = e.local.Authenticate(ctx, "  Alice ", pw)
	require.NoError(t, err, "usernames are normalised before lookup")
	require.Equal(t, "alice", id.Username)
}

// Every failure looks the same, and the ones without a real hash to check
// spend one dummy argon2 verification instead (doc 10 §4.1).
func TestLocalAuthenticateFailures(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	pw := testPassword()
	e.addUser(t, "alice", pw, api.RoleViewer)
	e.addUser(t, "nopass", "", api.RoleViewer) // e.g. a row without a password hash

	realDummy := e.hasher.dummy
	dummyCalls := 0
	e.hasher.dummy = func() string { dummyCalls++; return realDummy() }

	tests := []struct {
		name      string
		username  string
		password  string
		wantDummy bool
	}{
		{"wrong password", "alice", pw + "x", false},
		{"unknown user", "mallory", pw, true},
		{"empty password", "alice", "", true},
		{"user without password", "nopass", pw, true},
		{"empty username", "", pw, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dummyCalls = 0
			id, err := e.local.Authenticate(ctx, tt.username, tt.password)
			require.ErrorIs(t, err, ErrInvalidCredentials)
			require.Equal(t, "invalid username or password", err.Error())
			require.Nil(t, id)
			if tt.wantDummy {
				require.Equal(t, 1, dummyCalls, "one dummy verification")
			} else {
				require.Equal(t, 0, dummyCalls, "a real hash was verified instead")
			}
		})
	}
}

func TestLocalRehashesWeakerHash(t *testing.T) {
	weak := Params{MemoryKiB: 32, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
	current := Params{MemoryKiB: 128, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}
	e := newEnv(t, current)
	ctx := context.Background()
	pw := testPassword()

	// Stored by an older hub with weaker parameters, and flagged must-change.
	e.hasher = NewHasher(weak)
	u := e.addUser(t, "alice", pw, api.RoleViewer)
	require.NoError(t, e.st.SetUserPassword(ctx, u.ID, u.PasswordHash, true))
	e.hasher = e.local.hasher

	_, err := e.local.Authenticate(ctx, "alice", pw)
	require.NoError(t, err)
	after, err := e.st.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.NotEqual(t, u.PasswordHash, after.PasswordHash)
	require.Contains(t, after.PasswordHash, "$m=128,t=2,p=1$", "upgraded to the current parameters")
	require.True(t, after.MustChangePassword, "the must-change flag survives the upgrade")
	ok, rehash, err := e.local.hasher.Verify(after.PasswordHash, pw)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, rehash)

	// A wrong password never triggers an upgrade; a current hash isn't rewritten.
	_, err = e.local.Authenticate(ctx, "alice", "wrong-"+pw)
	require.ErrorIs(t, err, ErrInvalidCredentials)
	_, err = e.local.Authenticate(ctx, "alice", pw)
	require.NoError(t, err)
	again, err := e.st.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, after.PasswordHash, again.PasswordHash)
}

func TestLocalCorruptHash(t *testing.T) {
	e := newEnv(t, cheapParams)
	ctx := context.Background()
	u := e.addUser(t, "alice", testPassword(), api.RoleViewer)
	require.NoError(t, e.st.SetUserPassword(ctx, u.ID, "$argon2id$garbage", false))

	_, err := e.local.Authenticate(ctx, "alice", "anything-at-all")
	require.ErrorIs(t, err, ErrInvalidCredentials)
	require.Contains(t, e.logs.String(), "stored password hash is unusable")
	require.Contains(t, e.logs.String(), u.ID)
	require.NotContains(t, e.logs.String(), "garbage", "the hash itself is not logged")
	require.NotContains(t, e.logs.String(), "anything-at-all")
}

func TestLocalStoreError(t *testing.T) {
	e := newEnv(t, cheapParams)
	require.NoError(t, e.st.Close())
	_, err := e.local.Authenticate(context.Background(), "alice", testPassword())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrInvalidCredentials, "a broken store is an internal error, not bad credentials")
}
