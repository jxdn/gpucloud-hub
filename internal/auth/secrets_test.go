package auth

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewSessionID(t *testing.T) {
	re := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	seen := map[string]bool{}
	for range 500 {
		id := NewSessionID()
		require.Regexp(t, re, id, "32 bytes, base64url, no padding")
		require.True(t, looksLikeSessionID(id))
		require.False(t, seen[id])
		seen[id] = true
	}
	for _, bad := range []string{"", "x", strings.Repeat("A", 42), strings.Repeat("A", 44), strings.Repeat("+", 43), strings.Repeat("A", 42) + "="} {
		require.False(t, looksLikeSessionID(bad), bad)
	}
}

func TestNewAPITokenSecret(t *testing.T) {
	re := regexp.MustCompile(`^hub_pat_[0-9A-Za-z]{40}$`)
	seen := map[string]bool{}
	counts := map[rune]int{}
	for range 2000 {
		secret, prefix := NewAPITokenSecret()
		require.Regexp(t, re, secret)
		require.Equal(t, secret[len("hub_pat_"):len("hub_pat_")+12], prefix)
		require.True(t, looksLikeAPIToken(secret))
		require.False(t, seen[secret])
		seen[secret] = true
		for _, r := range secret[len("hub_pat_"):] {
			counts[r]++
		}
	}
	require.Len(t, counts, 62, "every base62 character shows up")
	for r, n := range counts { // 80000 draws, 1290 expected each
		require.InDelta(t, 80000/62, n, 300, "character %q looks biased", r)
	}
	for _, bad := range []string{"", "hub_pat_", "hub_pat_" + strings.Repeat("a", 39), "hub_pat_" + strings.Repeat("a", 41),
		"hub_pat_" + strings.Repeat("a", 39) + "-", "HUB_PAT_" + strings.Repeat("a", 40), strings.Repeat("a", 48)} {
		require.False(t, looksLikeAPIToken(bad), bad)
	}
}

func TestSessionCookieFlags(t *testing.T) {
	c := SessionCookie("abc", 24*time.Hour)
	require.Equal(t, "hub_session", c.Name)
	require.Equal(t, "abc", c.Value)
	require.Equal(t, "/", c.Path)
	require.Equal(t, 86400, c.MaxAge)
	require.True(t, c.HttpOnly)
	require.True(t, c.Secure)
	require.Equal(t, http.SameSiteLaxMode, c.SameSite)
	require.Equal(t, "hub_session=abc; Path=/; Max-Age=86400; HttpOnly; Secure; SameSite=Lax", c.String())

	cl := ClearSessionCookie()
	require.Equal(t, "hub_session=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax", cl.String())
}
