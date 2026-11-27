package auth

import (
	"math"
	"net/netip"
	"sync"
	"time"
)

// Login rate limits (doc 10 §8): attempts per minute.
const (
	DefaultLoginsPerUserIP = 5
	DefaultLoginsPerIP     = 30
)

// limiterSweep is how often idle buckets are dropped.
const limiterSweep = time.Minute

// Limiter is an in-memory token-bucket limiter for credential checks: one
// bucket per (username, IP) and one per IP, each refilling over a minute.
// An attempt is allowed only when both buckets have a token, and then takes
// one from each.
type Limiter struct {
	mu        sync.Mutex
	now       func() time.Time
	perUserIP float64
	perIP     float64
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
	size   float64
}

// NewLimiter returns a limiter allowing perUserIP and perIP attempts per minute.
func NewLimiter(perUserIP, perIP int, now func() time.Time) *Limiter {
	return &Limiter{
		now:       now,
		perUserIP: float64(perUserIP),
		perIP:     float64(perIP),
		buckets:   make(map[string]*bucket),
		lastSweep: now(),
	}
}

// Allow records an attempt for username (normalised) from ip. When it is not
// allowed, retryAfter says when the next attempt would be. IPv6 clients are
// counted per /64 (see clientKey).
func (l *Limiter) Allow(username, ip string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)
	client := clientKey(ip)

	// The IP bucket first, so a flood from one address doesn't create a
	// (username, IP) bucket for every name it tries.
	ipB := l.bucket("ip\x00"+client, l.perIP, now)
	if ipB.tokens < 1 {
		return false, ipB.wait()
	}
	userB := l.bucket("user\x00"+username+"\x00"+client, l.perUserIP, now)
	if userB.tokens < 1 {
		return false, userB.wait()
	}
	ipB.tokens--
	userB.tokens--
	return true, 0
}

// AllowIP records an attempt that charges only the IP's budget, for attempts
// whose username can't be valid and must not become a key.
func (l *Limiter) AllowIP(ip string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)
	ipB := l.bucket("ip\x00"+clientKey(ip), l.perIP, now)
	if ipB.tokens < 1 {
		return false, ipB.wait()
	}
	ipB.tokens--
	return true, 0
}

// clientKey is the limiter's key for a client address. An IPv6 client is
// keyed by its /64: one host usually controls a whole /64, so per-address
// buckets would let it rotate addresses past the limit. IPv4 (also when
// IPv4-mapped) is keyed per address; anything unparsable is used as is.
func clientKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}

// bucket returns the bucket for key, refilled up to now.
func (l *Limiter) bucket(key string, size float64, now time.Time) *bucket {
	b, found := l.buckets[key]
	if !found {
		b = &bucket{tokens: size, last: now, size: size}
		l.buckets[key] = b
		return b
	}
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = math.Min(b.size, b.tokens+elapsed.Minutes()*b.size)
		b.last = now
	}
	return b
}

// wait is how long until the bucket has one token, rounded up to a second.
func (b *bucket) wait() time.Duration {
	d := time.Duration((1 - b.tokens) / b.size * float64(time.Minute)).Round(time.Millisecond)
	return max(time.Second, time.Duration(math.Ceil(d.Seconds()))*time.Second)
}

// sweep drops buckets that have been idle long enough to be full again.
func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < limiterSweep {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.last) >= time.Minute {
			delete(l.buckets, k)
		}
	}
}
