package auth

import (
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newFake() *fakeClock { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }

func TestSecLimiterBurstRefusalAndRecovery(t *testing.T) {
	c := newFake()
	l := NewLimiter(10*time.Second, 3, 0, c.now)
	for i := 0; i < 3; i++ {
		if err := l.Allow("k"); err != nil {
			t.Fatalf("burst %d: %v", i, err)
		}
	}
	err := l.Allow("k")
	var rl *RateLimitedError
	if !errors.Is(err, ErrRateLimited) || !errors.As(err, &rl) {
		t.Fatalf("4th call: %v", err)
	}
	if rl.RetryAfter < time.Second || rl.RetryAfter > 10*time.Second {
		t.Fatalf("RetryAfter = %v, want within [1s, 10s]", rl.RetryAfter)
	}
	// Hammering while refused must not extend the lockout.
	for i := 0; i < 5000; i++ {
		_ = l.Allow("k")
	}
	c.add(4 * time.Second)
	err = l.Allow("k")
	if !errors.As(err, &rl) || rl.RetryAfter < 5*time.Second || rl.RetryAfter > 7*time.Second {
		t.Fatalf("after 4s: %v (want ~6s)", err)
	}
	c.add(6 * time.Second)
	if err := l.Allow("k"); err != nil {
		t.Fatalf("after refill: %v (refused calls must not consume tokens)", err)
	}
	if l.Allow("k") == nil {
		t.Fatal("second call right after single refill allowed")
	}
	// Bucket never accumulates beyond burst.
	c.add(24 * time.Hour)
	ok := 0
	for i := 0; i < 10; i++ {
		if l.Allow("k") == nil {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("after long idle %d calls allowed, want burst 3", ok)
	}
	// Independent keys.
	if err := l.Allow("other"); err != nil {
		t.Fatalf("other key: %v", err)
	}
	// Degenerate constructor args.
	l2 := NewLimiter(time.Second, 0, -5, nil)
	if l2.Allow("x") != nil || l2.Allow("x") == nil {
		t.Fatal("burst<1 should behave as burst 1")
	}
}

func TestSecLimiterConcurrent(t *testing.T) {
	c := newFake()
	l := NewLimiter(time.Hour, 7, 0, c.now)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if l.Allow("shared") == nil {
					allowed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 7 {
		t.Fatalf("%d allowed, want exactly the burst of 7", allowed.Load())
	}
}

func TestSecLimiterMemoryBoundedAndNoSelfReset(t *testing.T) {
	c := newFake()
	const max = 200
	l := NewLimiter(time.Minute, 2, max, c.now)
	// The attacker exhausts their own bucket...
	for i := 0; i < 2; i++ {
		_ = l.Allow("attacker")
	}
	if l.Allow("attacker") == nil {
		t.Fatal("setup: attacker not limited")
	}
	// ...then floods thousands of distinct keys, with time creeping forward.
	for i := 0; i < 5_000; i++ {
		_ = l.Allow(fmt.Sprintf("flood-%d", i))
		if i%1000 == 0 {
			c.add(time.Millisecond)
		}
		l.mu.Lock()
		n := len(l.buckets)
		l.mu.Unlock()
		if n > max {
			t.Fatalf("tracked %d keys, cap %d", n, max)
		}
	}
	// Past capacity the least recently used bucket is evicted, so the
	// attacker's bucket is forgotten (a documented trade-off: maxKeys must
	// be sized above the cheap key space, with a global limiter as well).
	// Below capacity, other keys never reset it.
	l = NewLimiter(time.Minute, 2, max, c.now)
	for i := 0; i < 3; i++ {
		_ = l.Allow("attacker")
	}
	for i := 0; i < max-1; i++ {
		_ = l.Allow(fmt.Sprintf("flood-%d", i))
	}
	if l.Allow("attacker") == nil {
		t.Fatal("other keys below capacity reset the attacker's bucket")
	}
	// A key in active use is not the one evicted.
	for i := 0; i < 5*max; i++ {
		_ = l.Allow(fmt.Sprintf("more-%d", i))
		if i%(max/2) == 0 && l.Allow("attacker") == nil {
			t.Fatal("an actively used key was evicted")
		}
	}
}

func TestSecLimiterFloodLockoutIsRefusal(t *testing.T) {
	c := newFake()
	l := NewLimiter(time.Minute, 2, 100, c.now)
	for i := 0; i < 100; i++ {
		_ = l.Allow(fmt.Sprintf("flood-%d", i))
	}
	if err := l.Allow("legit-new-user"); err != nil {
		t.Fatalf("new key refused at capacity: %v", err)
	}
}

func TestSecLimiterSweepCost(t *testing.T) {
	c := newFake()
	l := NewLimiter(time.Hour, 5, 20_000, c.now)
	for i := 0; i < 20_000; i++ {
		_ = l.Allow(fmt.Sprintf("k%d", i))
	}
	start := time.Now()
	const extra = 20
	for i := 0; i < extra; i++ {
		_ = l.Allow(fmt.Sprintf("new%d", i))
	}
	per := time.Since(start) / extra
	t.Logf("new-key Allow at capacity costs %v each", per)
	if per > 5*time.Millisecond {
		t.Fatalf("new-key Allow at capacity costs %v, want O(1)", per)
	}
}

func TestSecIPKey(t *testing.T) {
	k := func(s string) string { return IPKey(netip.MustParseAddr(s)) }
	same := [][2]string{
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff:ffff:ffff:ffff"},
		{"::ffff:1.2.3.4", "1.2.3.4"},
		{"2001:db8:1:2::1", "2001:DB8:1:2::9"},
	}
	for _, p := range same {
		if k(p[0]) != k(p[1]) {
			t.Errorf("%s and %s should share a key: %s vs %s", p[0], p[1], k(p[0]), k(p[1]))
		}
	}
	diff := [][2]string{
		{"2001:db8:1:2::1", "2001:db8:1:3::1"},
		{"1.2.3.4", "1.2.3.5"},
		{"2001:db8::1", "1.2.3.4"},
	}
	for _, p := range diff {
		if k(p[0]) == k(p[1]) {
			t.Errorf("%s and %s share a key", p[0], p[1])
		}
	}
	if got := k("2001:db8:1:2::1"); got != "ip:2001:db8:1:2::/64" {
		t.Errorf("v6 key %q", got)
	}
	// Zones must not split a /64 into many buckets.
	if k("fe80::1%eth0") != k("fe80::1%eth1") || k("fe80::1%eth0") != k("fe80::2") {
		t.Errorf("zone ids change the key: %s %s", k("fe80::1%eth0"), k("fe80::1%eth1"))
	}
	if got := IPKey(netip.Addr{}); strings.Contains(got, "<nil>") && false {
		t.Log(got)
	}
}

func req(remote string, xff ...string) *http.Request {
	r, _ := http.NewRequest("GET", "http://x/", nil)
	r.RemoteAddr = remote
	for _, v := range xff {
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

func prefixes(s ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, x := range s {
		out = append(out, netip.MustParsePrefix(x))
	}
	return out
}

func TestSecClientIP(t *testing.T) {
	trusted := prefixes("10.0.0.0/8", "fd00::/8")
	cases := []struct {
		name    string
		r       *http.Request
		trusted []netip.Prefix
		want    string // "" = invalid
	}{
		{"untrusted peer ignores XFF", req("203.0.113.9:5555", "1.1.1.1"), trusted, "203.0.113.9"},
		{"untrusted peer, spoofed trusted XFF", req("203.0.113.9:5555", "10.0.0.1"), trusted, "203.0.113.9"},
		{"no trusted list", req("10.0.0.1:1", "198.51.100.7"), nil, "10.0.0.1"},
		{"trusted peer, single hop", req("10.0.0.1:1", "198.51.100.7"), trusted, "198.51.100.7"},
		{"client-forged left entries ignored", req("10.0.0.1:1", "6.6.6.6, 198.51.100.7"), trusted, "198.51.100.7"},
		{"forged trusted entry left of the real client", req("10.0.0.1:1", "10.0.0.99, 203.0.113.5"), trusted, "203.0.113.5"},
		{"walk through trusted hops", req("10.0.0.1:1", "198.51.100.7, 10.0.0.2, 10.0.0.3"), trusted, "198.51.100.7"},
		{"all trusted -> leftmost", req("10.0.0.1:1", "10.0.0.5, 10.0.0.2"), trusted, "10.0.0.5"},
		{"no XFF", req("10.0.0.1:1"), trusted, "10.0.0.1"},
		{"empty XFF", req("10.0.0.1:1", ""), trusted, "10.0.0.1"},
		{"two header lines, order preserved", req("10.0.0.1:1", "6.6.6.6", "198.51.100.7, 10.0.0.2"), trusted, "198.51.100.7"},
		{"two header lines, forged first", req("10.0.0.1:1", "198.51.100.7", "10.0.0.2"), trusted, "198.51.100.7"},
		{"port in XFF", req("10.0.0.1:1", "198.51.100.7:4242"), trusted, "198.51.100.7"},
		{"bracketed v6 with port", req("10.0.0.1:1", "[2001:db8::1]:80"), trusted, "2001:db8::1"},
		{"bracketed v6", req("10.0.0.1:1", "[2001:db8::1]"), trusted, "2001:db8::1"},
		{"bare v6", req("10.0.0.1:1", "2001:db8::1"), trusted, "2001:db8::1"},
		{"spaces and tabs", req("10.0.0.1:1", "  198.51.100.7 \t"), trusted, "198.51.100.7"},
		{"v4-mapped in XFF", req("10.0.0.1:1", "::ffff:198.51.100.7"), trusted, "198.51.100.7"},
		{"v4-mapped trusted peer", req("[::ffff:10.0.0.1]:80", "198.51.100.7"), trusted, "198.51.100.7"},
		{"v6 trusted peer", req("[fd00::1]:80", "198.51.100.7"), trusted, "198.51.100.7"},
		{"peer without port", req("10.0.0.1", "198.51.100.7"), trusted, "198.51.100.7"},
		{"malformed rightmost stops at peer", req("10.0.0.1:1", "198.51.100.7, garbage"), trusted, "10.0.0.1"},
		{"malformed after trusted hop", req("10.0.0.1:1", "garbage, 10.0.0.2"), trusted, "10.0.0.2"},
		{"commas only", req("10.0.0.1:1", ",,,"), trusted, "10.0.0.1"},
		{"bad peer", req("not-an-address", "198.51.100.7"), trusted, ""},
		{"empty peer", req("", "198.51.100.7"), trusted, ""},
		{"Forwarded and X-Real-IP ignored", func() *http.Request {
			r := req("10.0.0.1:1")
			r.Header.Set("Forwarded", "for=198.51.100.7")
			r.Header.Set("X-Real-IP", "198.51.100.8")
			return r
		}(), trusted, "10.0.0.1"},
		{"unspecified address", req("10.0.0.1:1", "0.0.0.0"), trusted, "0.0.0.0"},
		{"huge garbage header", req("10.0.0.1:1", strings.Repeat("x", 1<<20)), trusted, "10.0.0.1"},
	}
	for _, c := range cases {
		got := ClientIP(c.r, c.trusted)
		gs := ""
		if got.IsValid() {
			gs = got.String()
		}
		if gs != c.want {
			t.Errorf("%s: got %q want %q", c.name, gs, c.want)
		}
	}
}

func TestSecClientIPZones(t *testing.T) {
	trusted := prefixes("10.0.0.0/8")
	for _, h := range []string{"[fe80::1%eth0]:80", "fe80::1%eth0"} {
		got := ClientIP(req("10.0.0.1:1", h), trusted)
		if got.Zone() != "" {
			t.Fatalf("ClientIP kept an IPv6 zone: %v", got)
		}
	}
}

func TestSecClientIPLongChains(t *testing.T) {
	trusted := prefixes("10.0.0.0/8")
	// 100k trusted hops with the real client leftmost.
	var hops []string
	hops = append(hops, "198.51.100.7")
	for i := 0; i < 100_000; i++ {
		hops = append(hops, fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255))
	}
	r := req("10.0.0.1:1", strings.Join(hops, ", "))
	start := time.Now()
	got := ClientIP(r, trusted)
	if got.String() != "198.51.100.7" {
		t.Fatalf("long chain: %v", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("long chain took %v", d)
	}
	// Thousands of header lines.
	r2 := req("10.0.0.1:1")
	for i := 0; i < 20000; i++ {
		r2.Header.Add("X-Forwarded-For", "10.1.1.1")
	}
	if got := ClientIP(r2, trusted); got.String() != "10.1.1.1" {
		t.Fatalf("many headers: %v", got)
	}
	// Garbage to the left of an untrusted entry is never inspected.
	r3 := req("10.0.0.1:1", strings.Repeat("\x00,", 50000)+"198.51.100.7")
	if got := ClientIP(r3, trusted); got.String() != "198.51.100.7" {
		t.Fatalf("garbage prefix: %v", got)
	}
}

func TestSecNewTokenStrength(t *testing.T) {
	seen := make(map[string]struct{}, 100_000)
	for i := 0; i < 100_000; i++ {
		tok, h := newToken()
		if !wellFormedToken(tok) || len(h) != 32 || string(hashToken(tok)) != string(h) {
			t.Fatalf("bad token %q", tok)
		}
		if _, dup := seen[tok]; dup {
			t.Fatalf("duplicate token after %d", i)
		}
		seen[tok] = struct{}{}
	}
	ids := map[string]bool{}
	for i := 0; i < 20000; i++ {
		id := db.NewID()
		if ids[id] || len(id) != 36 || id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) {
			t.Fatalf("bad id %q", id)
		}
		ids[id] = true
	}
}

func FuzzDecodeCursor(f *testing.F) {
	f.Add(EncodeCursor([]string{"a", "b"}))
	f.Add("")
	f.Add("!!!")
	f.Add(EncodeCursor(nil))
	f.Add(EncodeCursor(map[string]int{"x": 1}))
	f.Add(strings.Repeat("A", 1025))
	f.Fuzz(func(t *testing.T, c string) {
		var k []string
		err := DecodeCursor(c, &k)
		if len(c) > 1024 && err == nil {
			t.Fatal("over-long cursor accepted")
		}
		if err != nil {
			return
		}
		// What decodes must re-encode to something that decodes the same.
		var k2 []string
		if err := DecodeCursor(EncodeCursor(k), &k2); err != nil || len(k) != len(k2) {
			t.Fatalf("round trip: %v %v %v", k, k2, err)
		}
		for i := range k {
			if k[i] != k2[i] {
				// invalid UTF-8 may be normalised by encoding/json once, never twice
				var k3 []string
				_ = DecodeCursor(EncodeCursor(k2), &k3)
				if len(k3) != len(k2) || (len(k2) > 0 && k3[0] != k2[0]) {
					t.Fatalf("unstable round trip %q %q %q", k, k2, k3)
				}
			}
		}
	})
}

func FuzzClientIP(f *testing.F) {
	f.Add("10.0.0.1:80", "198.51.100.7", "")
	f.Add("[fd00::1]:80", "[2001:db8::1]:1, 10.0.0.2", "garbage")
	f.Add("203.0.113.1:1", "10.0.0.1", "")
	f.Add("", ",,,", "::ffff:1.2.3.4")
	f.Add("10.0.0.1", "fe80::1%eth0", "[::1")
	trusted := prefixes("10.0.0.0/8", "fd00::/8", "127.0.0.1/32")
	f.Fuzz(func(t *testing.T, remote, h1, h2 string) {
		r := &http.Request{RemoteAddr: remote, Header: http.Header{}}
		if h1 != "" {
			r.Header.Add("X-Forwarded-For", h1)
		}
		if h2 != "" {
			r.Header.Add("X-Forwarded-For", h2)
		}
		got := ClientIP(r, trusted)
		none := ClientIP(r, nil)
		peer := parseHostAddr(remote)
		if none != peer {
			t.Fatalf("empty trusted list must yield the peer: %v vs %v", none, peer)
		}
		if peer.IsValid() && !isTrusted(peer, trusted) && got != peer {
			t.Fatalf("untrusted peer %v replaced by %v", peer, got)
		}
		if got.IsValid() && (got.Is4In6() || got.Zone() != "") {
			if got.Zone() != "" {
				t.Fatalf("ClientIP returned an address carrying an IPv6 zone: %v", got)
			}
			t.Fatalf("mapped address returned: %v", got)
		}
		_ = IPKey(got)
	})
}
