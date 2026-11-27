package auth

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestHashRoundTripDefaultParams(t *testing.T) {
	h := NewHasher(DefaultParams())
	pw := testPassword()
	enc, err := h.Hash(pw)
	require.NoError(t, err)
	// 16-byte salt = 22 base64 chars, 32-byte key = 43, no padding (PHC).
	require.Regexp(t, `^\$argon2id\$v=19\$m=19456,t=2,p=1\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`, enc)
	require.NotContains(t, enc, pw)

	ok, rehash, err := h.Verify(enc, pw)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, rehash, "current parameters need no re-hash")

	ok, rehash, err = h.Verify(enc, pw+"x")
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, rehash)
}

func TestHashUsesFreshSalt(t *testing.T) {
	h := NewHasher(cheapParams)
	a, err := h.Hash("same password here")
	require.NoError(t, err)
	b, err := h.Hash("same password here")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	for _, enc := range []string{a, b} {
		ok, _, err := h.Verify(enc, "same password here")
		require.NoError(t, err)
		require.True(t, ok)
	}
}

func TestNeedsRehashWhenStoredParamsAreWeaker(t *testing.T) {
	current := Params{MemoryKiB: 128, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}
	h := NewHasher(current)
	tests := []struct {
		name   string
		stored Params
		want   bool
	}{
		{"same", current, false},
		{"less memory", Params{MemoryKiB: 64, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 32}, true},
		{"fewer passes", Params{MemoryKiB: 128, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}, true},
		{"shorter salt", Params{MemoryKiB: 128, Time: 2, Threads: 1, SaltLen: 8, KeyLen: 32}, true},
		{"shorter key", Params{MemoryKiB: 128, Time: 2, Threads: 1, SaltLen: 16, KeyLen: 16}, true},
		{"stronger", Params{MemoryKiB: 256, Time: 3, Threads: 1, SaltLen: 16, KeyLen: 32}, false},
		{"more threads only", Params{MemoryKiB: 128, Time: 2, Threads: 2, SaltLen: 16, KeyLen: 32}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc, err := NewHasher(tt.stored).Hash("correct password")
			require.NoError(t, err)
			ok, rehash, err := h.Verify(enc, "correct password")
			require.NoError(t, err)
			require.True(t, ok, "stored parameters are used to verify")
			require.Equal(t, tt.want, rehash)

			_, rehash, err = h.Verify(enc, "wrong password")
			require.NoError(t, err)
			require.False(t, rehash, "never re-hash on a failed login")
		})
	}
}

func TestMalformedHashes(t *testing.T) {
	h := NewHasher(cheapParams)
	good, err := h.Hash("whatever")
	require.NoError(t, err)
	parts := strings.Split(good, "$")
	salt, key := parts[4], parts[5]

	for name, enc := range map[string]string{
		"empty":            "",
		"plain text":       "hunter2hunter2",
		"bcrypt":           "$2a$10$abcdefghijklmnopqrstuuJ8u1e0aU7Yx2sCGlW1rNw4d2c1g5Xwq",
		"argon2i":          "$argon2i$v=19$m=64,t=1,p=1$" + salt + "$" + key,
		"old version":      "$argon2id$v=16$m=64,t=1,p=1$" + salt + "$" + key,
		"missing part":     "$argon2id$v=19$m=64,t=1,p=1$" + salt,
		"extra part":       good + "$x",
		"params trailing":  "$argon2id$v=19$m=64,t=1,p=1,x=2$" + salt + "$" + key,
		"params order":     "$argon2id$v=19$t=1,m=64,p=1$" + salt + "$" + key,
		"bad salt b64":     "$argon2id$v=19$m=64,t=1,p=1$!!!$" + key,
		"padded key":       "$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + key + "=",
		"zero threads":     "$argon2id$v=19$m=64,t=1,p=0$" + salt + "$" + key,
		"zero time":        "$argon2id$v=19$m=64,t=0,p=1$" + salt + "$" + key,
		"huge memory":      "$argon2id$v=19$m=4194304,t=1,p=1$" + salt + "$" + key,
		"huge time":        "$argon2id$v=19$m=64,t=1000,p=1$" + salt + "$" + key,
		"memory over cap":  "$argon2id$v=19$m=262145,t=1,p=1$" + salt + "$" + key,
		"time over cap":    "$argon2id$v=19$m=64,t=11,p=1$" + salt + "$" + key,
		"threads over cap": "$argon2id$v=19$m=1024,t=1,p=17$" + salt + "$" + key,
		"short key":        "$argon2id$v=19$m=64,t=1,p=1$" + salt + "$AAAA",
	} {
		t.Run(name, func(t *testing.T) {
			ok, rehash, err := h.Verify(enc, "whatever")
			require.ErrorIs(t, err, ErrMalformedHash)
			require.False(t, ok)
			require.False(t, rehash)
		})
	}
}

func TestVerifyDummy(t *testing.T) {
	h := NewHasher(cheapParams)
	h.VerifyDummy("anything")
	h.VerifyDummy("")
	d := h.dummy()
	require.Equal(t, d, h.dummy(), "computed once")
	_, _, err := h.Verify(d, "x")
	require.NoError(t, err, "the dummy is a well-formed hash with the hasher's parameters")
	p, _, _, err := decodeHash(d)
	require.NoError(t, err)
	require.Equal(t, cheapParams, p)
}

func TestCheckPassword(t *testing.T) {
	tests := []struct {
		name     string
		username string
		password string
		wantErr  string // substring; empty = accepted
	}{
		{"12 chars", "alice", "tqv8-mrz4-kw", ""},
		{"passphrase with spaces", "alice", "plum tractor velvet orbit", ""},
		{"no composition rules", "alice", "abcxyzmnopqrw", ""},
		{"128 chars", "alice", strings.Repeat("kq7", 42) + "zz", ""},
		{"11 chars", "alice", "tqv8-mrz4-k", "at least 12"},
		{"empty", "alice", "", "at least 12"},
		{"129 chars", "alice", strings.Repeat("kq7", 43), "at most 128"},
		{"runes not bytes: 12 runes", "alice", strings.Repeat("ä", 12), ""},
		{"runes not bytes: 11 runes is 22 bytes", "alice", strings.Repeat("ä", 11), "at least 12"},
		{"equals username", "alice.tan.long", "alice.tan.long", "same as the username"},
		{"equals username ignoring case", "alice.tan.long", "Alice.Tan.Long", "same as the username"},
		{"common", "alice", "password1234", "too common"},
		{"common ignoring case", "alice", "Password1234", "too common"},
		{"common digits", "alice", "123456789012", "too common"},
		{"common keyboard walk", "alice", "qwertyuiop12", "too common"},
		{"common year suffix", "alice", "Welcome@2026", "too common"},
		{"common repeated", "alice", "passwordpassword", "too common"},
		{"admin bootstrap guess", BootstrapUsername, "Administrator1", "too common"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckPassword(tt.username, tt.password)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			var pe *PolicyError
			require.True(t, errors.As(err, &pe), "want *PolicyError, got %v", err)
			require.Contains(t, err.Error(), tt.wantErr)
			if tt.password != "" {
				require.NotContains(t, err.Error(), tt.password, "the message never echoes the password")
			}
		})
	}
}

func TestCommonPasswordList(t *testing.T) {
	list := commonPasswords()
	require.Greater(t, len(list), 1000)
	for pw := range list {
		require.GreaterOrEqual(t, utf8.RuneCountInString(pw), MinPasswordLen,
			"%q: shorter entries are dead weight, the length rule rejects them", pw)
		require.Equal(t, strings.ToLower(pw), pw)
		require.Equal(t, strings.TrimSpace(pw), pw)
	}
	require.Contains(t, commonPasswordsTxt, "No third-party", "the file states where it comes from")
}

func TestGeneratePassword(t *testing.T) {
	re := regexp.MustCompile(`^[A-Z2-7]{20}$`)
	seen := map[string]bool{}
	for range 200 {
		pw := GeneratePassword()
		require.Regexp(t, re, pw)
		require.NoError(t, CheckPassword(BootstrapUsername, pw))
		require.False(t, seen[pw])
		seen[pw] = true
	}
}
