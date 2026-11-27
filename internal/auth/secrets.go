package auth

import (
	"crypto/rand"
	"encoding/base64"
	"strings"

	"github.com/jxdn/gpucloud-api/ids"
)

// Session IDs and API token secrets (doc 10 §6, §7). Only their SHA-256
// (ids.HashToken) is stored; the values themselves are never logged.
const (
	sessionIDBytes = 32
	sessionIDLen   = 43 // base64url of 32 bytes, no padding

	// APITokenPrefix starts every API token secret.
	APITokenPrefix   = "hub_pat_"
	apiTokenRandLen  = 40
	apiTokenShownLen = 12 // characters after APITokenPrefix kept as APIToken.Prefix
	base62           = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// NewSessionID returns 32 random bytes as unpadded base64url (43 characters).
func NewSessionID() string {
	b := make([]byte, sessionIDBytes)
	_, _ = rand.Read(b) // never fails (Go 1.24+): it aborts the program instead
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewAPITokenSecret returns "hub_pat_" + 40 random base62 characters, and the
// display prefix (the first 12 characters after "hub_pat_").
func NewAPITokenSecret() (secret, prefix string) {
	out := make([]byte, 0, apiTokenRandLen)
	buf := make([]byte, 64)
	for len(out) < apiTokenRandLen {
		_, _ = rand.Read(buf)
		for _, c := range buf {
			// 248 = 4*62: rejecting larger bytes keeps every character equally likely.
			if c < 248 && len(out) < apiTokenRandLen {
				out = append(out, base62[c%62])
			}
		}
	}
	return APITokenPrefix + string(out), string(out[:apiTokenShownLen])
}

// HashSecret returns the stored form of a session ID or token secret.
func HashSecret(s string) string { return ids.HashToken(s) }

// looksLikeSessionID is a cheap shape check before any database lookup.
func looksLikeSessionID(s string) bool {
	if len(s) != sessionIDLen {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil
}

// looksLikeAPIToken is a cheap shape check before any database lookup.
func looksLikeAPIToken(s string) bool {
	rest, ok := strings.CutPrefix(s, APITokenPrefix)
	if !ok || len(rest) != apiTokenRandLen {
		return false
	}
	for i := range len(rest) {
		if !strings.ContainsRune(base62, rune(rest[i])) {
			return false
		}
	}
	return true
}
