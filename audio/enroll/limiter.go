package enroll

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// SourceKey groups a peer address for per-source budgets: an IPv4 address
// (including IPv4-mapped IPv6) is its own source, an IPv6 address counts as
// its /64, since one host usually controls a whole /64. host may carry a port.
func SourceKey(host string) string {
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	a, e := netip.ParseAddr(host)
	if e != nil {
		return host
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}

// ipLimiter bounds redemption attempts per source (SourceKey): perMinute
// requests per fixed one-minute window, and a block of failWindow after
// failLimit refused attempts within failWindow. At most maxTracked sources
// are tracked. When the table is full of live entries, new sources share one
// overflow budget of perMinute requests (never blocked by failures): a flood
// of sources can neither evict the state of a throttled source nor lock out
// sources already tracked.
type ipLimiter struct {
	mu         sync.Mutex
	m          map[string]*ipState
	overflow   *ipState
	perMinute  int
	failLimit  int
	failWindow time.Duration
	maxTracked int
}

type ipState struct {
	window       time.Time
	n            int
	failStart    time.Time
	fails        int
	blockedUntil time.Time
}

func newIPLimiter(perMinute, failLimit int) *ipLimiter {
	return &ipLimiter{m: map[string]*ipState{}, overflow: &ipState{}, perMinute: perMinute, failLimit: failLimit, failWindow: 15 * time.Minute, maxTracked: 4096}
}

func (l *ipLimiter) expired(s *ipState, now time.Time) bool {
	return now.Sub(s.window) >= time.Minute && now.Sub(s.failStart) >= l.failWindow && !now.Before(s.blockedUntil)
}

func (l *ipLimiter) state(ip string, now time.Time) *ipState {
	s := l.m[ip]
	if s != nil {
		return s
	}
	if len(l.m) >= l.maxTracked {
		for k, v := range l.m {
			if l.expired(v, now) {
				delete(l.m, k)
			}
		}
		if len(l.m) >= l.maxTracked {
			return l.overflow
		}
	}
	s = &ipState{}
	l.m[ip] = s
	return s
}

// allow counts one attempt and reports whether it may proceed.
func (l *ipLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.state(SourceKey(ip), now)
	if now.Before(s.blockedUntil) {
		return false
	}
	if now.Sub(s.window) >= time.Minute {
		s.window, s.n = now, 0
	}
	s.n++
	return s.n <= l.perMinute
}

// fail records a refused attempt.
func (l *ipLimiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.state(SourceKey(ip), now)
	if s == l.overflow {
		return
	}
	if now.Sub(s.failStart) >= l.failWindow {
		s.failStart, s.fails = now, 0
	}
	s.fails++
	if s.fails >= l.failLimit {
		s.blockedUntil = now.Add(l.failWindow)
	}
}
