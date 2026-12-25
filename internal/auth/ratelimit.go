package auth

import (
	"container/list"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

var trustedProxyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// ExtractClientIP resolves the caller IP safely behind nginx-proxy + cloudflared.
// X-Real-IP is trusted ONLY when TCP RemoteAddr is on a trusted private/loopback proxy;
// X-Forwarded-For is never trusted because TRUST_DOWNSTREAM_PROXY preserves client-supplied values.
func ExtractClientIP(r *http.Request) netip.Addr {
	remote := parseRemoteAddr(r.RemoteAddr)
	if !remote.IsValid() {
		return netip.Addr{}
	}
	if isTrustedProxy(remote) {
		if vals := r.Header.Values("X-Real-IP"); len(vals) == 1 {
			if raw := strings.TrimSpace(vals[0]); raw != "" {
				if addr, err := netip.ParseAddr(raw); err == nil {
					return addr.Unmap()
				}
			}
		}
	}
	return remote
}

// RateLimitIPKey buckets IPv4 by /32 and IPv6 by /64 to prevent IPv6 rotation bypasses.
func RateLimitIPKey(addr netip.Addr) string {
	if !addr.IsValid() {
		return "unknown"
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, 64).Masked().String()
}

func parseRemoteAddr(raw string) netip.Addr {
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

func isTrustedProxy(addr netip.Addr) bool {
	for _, pfx := range trustedProxyPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

type bucket struct {
	key      string
	tokens   float64
	lastSeen time.Time
}

// Limiter is a bounded, concurrency-safe LRU token-bucket rate limiter.
type Limiter struct {
	mu         sync.Mutex
	ratePerSec float64
	burst      float64
	maxEntries int
	buckets    map[string]*list.Element
	order      *list.List // front = oldest, back = most recently used
	nowFn      func() time.Time
}

func NewLimiter(perMinute int, burst int) *Limiter {
	if perMinute < 1 {
		perMinute = 1
	}
	if burst < 1 {
		burst = perMinute
	}
	return &Limiter{
		ratePerSec: float64(perMinute) / 60.0,
		burst:      float64(burst),
		maxEntries: 4096,
		buckets:    make(map[string]*list.Element),
		order:      list.New(),
		nowFn:      time.Now,
	}
}

func (l *Limiter) evictIfFull(now time.Time) {
	if len(l.buckets) < l.maxEntries {
		return
	}
	cutoff := now.Add(-10 * time.Minute)
	inspected := 0
	for el := l.order.Front(); el != nil && inspected < 64; {
		next := el.Next()
		b := el.Value.(*bucket)
		inspected++
		if b.lastSeen.Before(cutoff) {
			l.order.Remove(el)
			delete(l.buckets, b.key)
		}
		el = next
	}
	for len(l.buckets) >= l.maxEntries {
		front := l.order.Front()
		if front == nil {
			break
		}
		b := front.Value.(*bucket)
		l.order.Remove(front)
		delete(l.buckets, b.key)
	}
}

// IsThrottled reports whether key currently has fewer than 1 token without consuming tokens or creating entries.
func (l *Limiter) IsThrottled(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	el, ok := l.buckets[key]
	if !ok {
		return false
	}
	b := el.Value.(*bucket)
	now := l.nowFn()
	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed*l.ratePerSec)
		b.lastSeen = now
	}
	return b.tokens < 1.0
}

func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFn()
	if el, ok := l.buckets[key]; ok {
		b := el.Value.(*bucket)
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.ratePerSec)
			b.lastSeen = now
		}
		l.order.MoveToBack(el)
		if b.tokens < 1.0 {
			return false
		}
		b.tokens -= 1.0
		return true
	}

	l.evictIfFull(now)
	b := &bucket{
		key:      key,
		tokens:   l.burst - 1,
		lastSeen: now,
	}
	l.buckets[key] = l.order.PushBack(b)
	return true
}
