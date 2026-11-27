package store

import (
	"encoding/json"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// The store's row types embed the API types, so a handler that writes a row
// with writeJSON instead of its .User/.APIToken would publish the password
// hash or token hash. The secret fields must never serialise (doc 10 §7:
// tokens and sessions stored hashed only; nothing secret is returned).
func TestStoreRowsNeverSerialiseSecrets(t *testing.T) {
	u := User{User: api.User{ID: "u-aaaaaaaaaa", Username: "alice"}, PasswordHash: "$argon2id$secret-hash"}
	b, err := json.Marshal(u)
	require.NoError(t, err)
	require.NotContains(t, string(b), "secret-hash", "store.User JSON: %s", b)

	tok := APIToken{APIToken: api.APIToken{ID: "t-aaaaaaaaaa", Name: "cli"}, TokenHash: "deadbeef-token-hash"}
	b, err = json.Marshal(tok)
	require.NoError(t, err)
	require.NotContains(t, string(b), "deadbeef-token-hash", "store.APIToken JSON: %s", b)
}
