package auth

import (
	"container/list"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter is a token-bucket rate limiter per key (an IP key from IPKey, or
// "user:"+id). It only slows callers down; it never disables an account.
// Every call is O(1). Safe for concurrent use.
type Limiter struct {
	limit   rate.Limit
	burst   int
	maxKeys int
	now     func() time.Time

	mu      sync.Mutex
	buckets map[string]*list.Element // of *bucket, in lru
	lru     list.List                // front: most recently used
}

type bucket struct {
	key string
	lim *rate.Limiter
}

// NewLimiter allows burst events at once and then one every interval, per
// key. now may be nil.
//
// At most maxKeys keys are tracked (default 100000). When the table is
// full the least recently used key is forgotten, which resets its bucket:
// a client that can mint maxKeys fresh keys between two of its own attempts
// escapes its limit. Size maxKeys well above the key space an attacker can
// cheaply cover in one refill period (IPKey already groups IPv6 by /64),
// and pair per-key limits with a global limiter (a second Limiter used with
// one constant key) so that key spraying is still bounded overall. A full
// table never refuses a new key: that would let a flood of keys lock out
// every legitimate client.
func NewLimiter(interval time.Duration, burst, maxKeys int, now func() time.Time) *Limiter {
	if maxKeys <= 0 {
		maxKeys = 100000
	}
	if burst < 1 {
		burst = 1
	}
	if now == nil {
		now = time.Now
	}
	return &Limiter{limit: rate.Every(interval), burst: burst, maxKeys: maxKeys, now: now, buckets: map[string]*list.Element{}}
}

// Allow takes one token for key. It returns nil, or a *RateLimitedError
// carrying how long until a token is available.
func (l *Limiter) Allow(key string) error {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	var b *rate.Limiter
	if el, ok := l.buckets[key]; ok {
		l.lru.MoveToFront(el)
		b = el.Value.(*bucket).lim
	} else {
		if l.lru.Len() >= l.maxKeys {
			old := l.lru.Back()
			l.lru.Remove(old)
			delete(l.buckets, old.Value.(*bucket).key)
		}
		b = rate.NewLimiter(l.limit, l.burst)
		l.buckets[key] = l.lru.PushFront(&bucket{key: key, lim: b})
	}
	r := b.ReserveN(now, 1)
	if !r.OK() {
		return &RateLimitedError{RetryAfter: time.Minute}
	}
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		if d < time.Second {
			d = time.Second
		}
		return &RateLimitedError{RetryAfter: d.Round(time.Second)}
	}
	return nil
}

// Check reports, without taking a token, whether Allow would succeed for
// key now: nil, or a *RateLimitedError. With Allow called only on failures
// it limits failures, not attempts.
func (l *Limiter) Check(key string) error {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	el, ok := l.buckets[key]
	if !ok {
		return nil
	}
	b := el.Value.(*bucket).lim
	if b.TokensAt(now) >= 1 {
		return nil
	}
	r := b.ReserveN(now, 1)
	d := r.DelayFrom(now)
	r.CancelAt(now)
	if d < time.Second {
		d = time.Second
	}
	return &RateLimitedError{RetryAfter: d.Round(time.Second)}
}

// Len reports how many keys the limiter tracks (at most its maxKeys).
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lru.Len()
}

// IPKey turns a client address into a limiter key. IPv6 addresses are
// grouped by /64, since one host usually controls a whole /64.
func IPKey(a netip.Addr) string {
	a = a.Unmap()
	if a.Is6() {
		p, _ := a.Prefix(64)
		return "ip:" + p.String()
	}
	return "ip:" + a.String()
}

// ClientIP returns the client address of r. X-Forwarded-For is honoured only
// when the direct peer is in a trusted prefix: the chain is walked right to
// left, skipping trusted hops, and the first untrusted address is the
// client. A malformed entry stops the walk at the last hop that was trusted.
func ClientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer := parseHostAddr(r.RemoteAddr)
	if !peer.IsValid() || !isTrusted(peer, trusted) {
		return peer
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a := parseHostAddr(strings.TrimSpace(hops[i]))
		if !a.IsValid() {
			return client
		}
		client = a
		if !isTrusted(a, trusted) {
			return a
		}
	}
	return client
}

// ViaHeader is the mark the core front door's edge bind sets on every
// request the edge forwarded (and its main bind strips).
const ViaHeader = "X-MediaVault-Via"

// ViaEdge reports whether r came in through the edge: exactly one
// X-MediaVault-Via, exactly "edge", from a trusted direct peer. Like
// X-Forwarded-For, the mark means nothing from any other peer.
func ViaEdge(r *http.Request, trusted []netip.Prefix) bool {
	v := r.Header.Values(ViaHeader)
	if len(v) != 1 || v[0] != "edge" {
		return false
	}
	peer := parseHostAddr(r.RemoteAddr)
	return peer.IsValid() && isTrusted(peer, trusted)
}

// ForwardedByUntrusted reports whether r carries X-Forwarded-For or
// X-MediaVault-Via from a direct peer outside trusted: ClientIP and ViaEdge
// ignored them and took the peer as the client, which behind a proxy
// missing from MEDIAVAULT_TRUSTED_PROXIES makes every client look like the
// proxy and no request come through the edge.
func ForwardedByUntrusted(r *http.Request, trusted []netip.Prefix) bool {
	if len(r.Header.Values("X-Forwarded-For")) == 0 && len(r.Header.Values(ViaHeader)) == 0 {
		return false
	}
	peer := parseHostAddr(r.RemoteAddr)
	return !peer.IsValid() || !isTrusted(peer, trusted)
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseHostAddr accepts "1.2.3.4", "1.2.3.4:80", "::1", "[::1]:80". Zones
// ("fe80::1%eth0") are dropped: they mean nothing off the peer's own link
// and would let a client append arbitrary text to a logged address. Junk,
// including anything longer than an address with a port could be, yields
// the zero Addr.
func parseHostAddr(s string) netip.Addr {
	if s == "" || len(s) > 128 {
		return netip.Addr{}
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().WithZone("").Unmap()
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}
	}
	return a.WithZone("").Unmap()
}
