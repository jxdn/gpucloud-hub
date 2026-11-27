package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLimiterPerUserIP(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for i := range 5 {
		ok, _ := l.Allow("alice", "192.0.2.1")
		require.True(t, ok, "attempt %d", i+1)
	}
	ok, wait := l.Allow("alice", "192.0.2.1")
	require.False(t, ok)
	require.Equal(t, 12*time.Second, wait, "one token per 12 s")

	ok, _ = l.Allow("alice", "192.0.2.2")
	require.True(t, ok, "another IP has its own budget")
	ok, _ = l.Allow("bob", "192.0.2.1")
	require.True(t, ok, "another username from the same IP too")

	c.Advance(12 * time.Second)
	ok, _ = l.Allow("alice", "192.0.2.1")
	require.True(t, ok, "refilled one token")
	ok, _ = l.Allow("alice", "192.0.2.1")
	require.False(t, ok)

	c.Advance(time.Minute)
	for range 5 {
		ok, _ = l.Allow("alice", "192.0.2.1")
		require.True(t, ok, "full again after a minute")
	}
}

func TestLimiterPerIP(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for i := range 30 {
		ok, _ := l.Allow(fmt.Sprintf("user%d", i), "203.0.113.9")
		require.True(t, ok)
	}
	ok, wait := l.Allow("fresh-name", "203.0.113.9")
	require.False(t, ok, "30 per minute per IP, whatever the usernames")
	require.Equal(t, 2*time.Second, wait, "one token per 2 s")
	_, exists := l.buckets["user\x00fresh-name\x00203.0.113.9"]
	require.False(t, exists, "a refused IP does not grow the per-user map")

	ok, _ = l.Allow("fresh-name", "203.0.113.10")
	require.True(t, ok)
}

func TestLimiterDeniedAttemptCostsNothing(t *testing.T) {
	c := newClock()
	l := NewLimiter(1, 30, c.Now)
	ok, _ := l.Allow("alice", "192.0.2.1")
	require.True(t, ok)
	for range 10 {
		ok, _ = l.Allow("alice", "192.0.2.1") // refused by the user bucket...
		require.False(t, ok)
	}
	for i := range 29 { // ...so the IP bucket still has 29 tokens
		ok, _ = l.Allow(fmt.Sprintf("u%d", i), "192.0.2.1")
		require.True(t, ok, "attempt %d", i)
	}
}

func TestLimiterSweepsIdleBuckets(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for i := range 100 {
		l.Allow(fmt.Sprintf("u%d", i), fmt.Sprintf("192.0.2.%d", i))
	}
	require.Len(t, l.buckets, 200)
	c.Advance(30 * time.Second)
	l.Allow("x", "198.51.100.1")
	require.Len(t, l.buckets, 202, "no sweep before a minute")
	c.Advance(31 * time.Second)
	l.Allow("y", "198.51.100.2")
	require.Len(t, l.buckets, 4, "idle buckets are gone; recent ones stay")
}

func TestClientKey(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"::ffff:192.0.2.1":     "192.0.2.1",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::9":      "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
		"::1":                  "::/64",
		"not-an-ip":            "not-an-ip",
		"":                     "",
	} {
		require.Equal(t, want, clientKey(in), in)
	}
}

// IPv6 clients share one budget per /64, so rotating addresses inside it
// doesn't reset the limit; another /64 has its own.
func TestLimiterIPv6PerSlash64(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 30, c.Now)
	for i := range 5 {
		ok, _ := l.Allow("alice", fmt.Sprintf("2001:db8:0:1::%x", i+1))
		require.True(t, ok)
	}
	ok, _ := l.Allow("alice", "2001:db8:0:1:ffff::1")
	require.False(t, ok, "same /64")
	ok, _ = l.Allow("alice", "2001:db8:0:2::1")
	require.True(t, ok, "another /64")
}

func TestLimiterAllowIP(t *testing.T) {
	c := newClock()
	l := NewLimiter(5, 3, c.Now)
	for range 3 {
		ok, _ := l.AllowIP("192.0.2.1")
		require.True(t, ok)
	}
	ok, wait := l.AllowIP("192.0.2.1")
	require.False(t, ok)
	require.Positive(t, wait)
	ok, _ = l.Allow("alice", "192.0.2.1")
	require.False(t, ok, "AllowIP spends the same per-IP budget")
	require.Len(t, l.buckets, 1, "and creates no per-user bucket")
}
