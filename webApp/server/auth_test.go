package console

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testSecret = "correct horse battery staple, but much longer"

// strong is a random base64url 32-byte value, like console-prep makes.
const strong = "kQ7vX2pLm9Rz4TbN8cYw1HfJ6sDg0aEuVxKiO3qPnZ5"

func strongN(n int) string { return strings.Repeat(strong, n/len(strong)+1)[:n] }

func TestNewSecretLengthAndNewline(t *testing.T) {
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{strong[:31], false},
		{strong[:31] + "\n", false},
		{strong[:31] + "\r\n", false},
		{strong[:32], true},
		{strong[:32] + "\n", true},
		{strong[:32] + "\r\n", true},
		{"", false},
		{strongN(512), true},
		{strongN(512) + "\n", true},
		{strongN(513), false},
		{strongN(4097), false},
		// Long enough but predictable.
		{strings.Repeat("a", 64), false},
		{strings.Repeat("ab", 64), false},
		{strings.Repeat("0123456789", 3) + "01", false}, // 10 symbols, ~106 bits
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabcdefghij", false},
	} {
		_, e := NewSecret([]byte(tc.in))
		if (e == nil) != tc.ok {
			t.Errorf("len %d: err %v, want ok=%v", len(tc.in), e, tc.ok)
		}
	}
	// A trailing newline is not part of the secret; other whitespace is.
	s, _ := NewSecret([]byte(testSecret + "\n"))
	if !s.Matches([]byte(testSecret)) || s.Matches([]byte(testSecret+"\n")) || s.Matches([]byte(testSecret+" ")) {
		t.Error("newline handling")
	}
}

func TestLoadSecretFile(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "s")
	if _, e := LoadSecret(p); e == nil {
		t.Fatal("missing file accepted")
	}
	if e := os.WriteFile(p, []byte(testSecret+"\n"), 0o400); e != nil {
		t.Fatal(e)
	}
	s, e := LoadSecret(p)
	if e != nil || !s.Matches([]byte(testSecret)) {
		t.Fatalf("load: %v", e)
	}
	if e := os.WriteFile(filepath.Join(d, "short"), []byte("tooshort-value\n"), 0o400); e != nil {
		t.Fatal(e)
	}
	// Refused, and the error never echoes file content.
	if _, e := LoadSecret(filepath.Join(d, "short")); e == nil || strings.Contains(e.Error(), "tooshort") {
		t.Fatalf("short secret: %v", e)
	}
}

func TestSecretMatches(t *testing.T) {
	s, _ := NewSecret([]byte(testSecret))
	for _, c := range []string{"", "x", testSecret[:len(testSecret)-1], testSecret + "x", strings.ToUpper(testSecret), " " + testSecret} {
		if s.Matches([]byte(c)) {
			t.Errorf("matched %q", c)
		}
	}
	if !s.Matches([]byte(testSecret)) {
		t.Error("right secret refused")
	}
	var zero Secret
	if zero.Matches(nil) || zero.Matches([]byte("")) {
		t.Error("zero Secret matched")
	}
}

// TestSecretCompareTiming is a coarse guard: comparing a candidate that
// shares a long prefix with the secret must not be measurably slower than one
// that differs in the first byte. Matches hashes both sides, so the work is
// identical; a byte-by-byte early-exit comparison would fail this.
func TestSecretCompareTiming(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("timing test")
	}
	long := strongN(MaxSecretBytes)
	s, _ := NewSecret([]byte(long))
	near := []byte(long[:len(long)-1] + "!")
	far := []byte("!" + long[1:])
	measure := func(c []byte) time.Duration {
		var ds []time.Duration
		for range 31 {
			st := time.Now()
			for range 200 {
				s.Matches(c)
			}
			ds = append(ds, time.Since(st))
		}
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	measure(near)
	a, b := measure(near), measure(far)
	r := float64(a) / float64(b)
	if r > 1.5 || r < 1/1.5 {
		t.Fatalf("near %v far %v ratio %.2f", a, b, r)
	}
}

func TestLimiterLockoutBackoff(t *testing.T) {
	l := NewLimiter(LimiterConfig{FreeFailures: 3, BaseLockout: 10 * time.Second, MaxLockout: 60 * time.Second, GlobalPerMin: 1000})
	now := time.Unix(1_000_000, 0)
	ip := "192.0.2.1"
	for i := 0; i < 2; i++ {
		if !l.Admit(ip, now).OK {
			t.Fatal("refused before lockout")
		}
		if d := l.Fail(ip, now); d != 0 {
			t.Fatalf("failure %d locked %v", i+1, d)
		}
	}
	l.Admit(ip, now)
	if d := l.Fail(ip, now); d != 10*time.Second {
		t.Fatalf("third failure: %v", d)
	}
	// Locked: refused without evaluation, and refusals do not extend.
	for i := 0; i < 5; i++ {
		if d := l.Admit(ip, now.Add(time.Second)); d.OK || d.Wait != 9*time.Second {
			t.Fatalf("locked admit: %+v", d)
		}
	}
	// Other sources are unaffected.
	if !l.Admit("192.0.2.2", now).OK {
		t.Fatal("other source refused")
	}
	// Backoff doubles, capped.
	now = now.Add(10 * time.Second)
	want := []time.Duration{20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if !l.Admit(ip, now).OK {
			t.Fatalf("step %d: still locked", i)
		}
		if d := l.Fail(ip, now); d != w {
			t.Fatalf("step %d: lockout %v want %v", i, d, w)
		}
		now = now.Add(w)
	}
	// Success clears the history.
	l.Admit(ip, now)
	l.Succeed(ip)
	l.Admit(ip, now)
	if d := l.Fail(ip, now); d != 0 {
		t.Fatalf("after success: %v", d)
	}
}

func TestLimiterForgetsOldFailures(t *testing.T) {
	l := NewLimiter(LimiterConfig{FreeFailures: 2, Forget: time.Hour})
	now := time.Unix(0, 0)
	l.Fail("a", now)
	l.Admit("a", now.Add(2*time.Hour))
	if d := l.Fail("a", now.Add(2*time.Hour)); d != 0 {
		t.Fatalf("old failure remembered: %v", d)
	}
}

func TestLimiterGlobalBudgetSlowsInsteadOfLocking(t *testing.T) {
	l := NewLimiter(LimiterConfig{GlobalPerMin: 3, GlobalDelay: time.Second, MaxDelay: 3 * time.Second, HardPerMin: 12, DelaySlots: 2, FreeFailures: 100})
	now := time.Unix(0, 0)
	// Successes never spend the budget.
	for i := 0; i < 50; i++ {
		if d := l.Admit("ok", now); !d.OK || d.Delay != 0 {
			t.Fatalf("success %d: %+v", i, d)
		}
		l.Succeed("ok")
	}
	for i := 0; i < 3; i++ {
		if d := l.Admit("src"+string(rune('a'+i)), now); !d.OK || d.Delay != 0 {
			t.Fatalf("attempt %d: %+v", i, d)
		}
		l.Fail("src"+string(rune('a'+i)), now)
	}
	// Budget spent: every source, a fresh one included, is slowed, not refused.
	if d := l.Admit("fresh", now.Add(10*time.Second)); !d.OK || d.Delay != time.Second {
		t.Fatalf("slowed: %+v", d)
	}
	for i := 0; i < 3; i++ {
		l.Fail("spray", now.Add(time.Second))
	}
	if d := l.Admit("fresh", now.Add(10*time.Second)); !d.OK || d.Delay != 2*time.Second {
		t.Fatalf("growing delay: %+v", d)
	}
	for i := 0; i < 6; i++ {
		l.Fail("spray", now.Add(time.Second))
	}
	// Far past the budget (HardPerMin): refused until the minute is over.
	if d := l.Admit("fresh", now.Add(10*time.Second)); d.OK || d.Wait != 50*time.Second {
		t.Fatalf("hard limit: %+v", d)
	}
	if d := l.Admit("fresh", now.Add(time.Minute)); !d.OK || d.Delay != 0 {
		t.Fatalf("budget not renewed: %+v", d)
	}
	// Only DelaySlots attempts wait at once.
	r1, ok1 := l.Slot()
	r2, ok2 := l.Slot()
	if _, ok3 := l.Slot(); !ok1 || !ok2 || ok3 {
		t.Fatal("slots", ok1, ok2, ok3)
	}
	r1()
	if r, ok := l.Slot(); !ok {
		t.Fatal("slot not released")
	} else {
		r()
	}
	r2()
}

func TestLimiterEvictionKeepsLockouts(t *testing.T) {
	l := NewLimiter(LimiterConfig{FreeFailures: 1, MaxSources: 8, GlobalPerMin: 1 << 20})
	now := time.Unix(0, 0)
	l.Fail("locked", now) // locked out for 30 s
	for i := 0; i < 50; i++ {
		l.Fail("spray"+string(rune('a'+i%26))+string(rune('a'+i/26)), now.Add(time.Duration(i)*time.Millisecond))
	}
	// Spraying many sources (all of which get locked too, FreeFailures=1)
	// may evict, but never more than the table and never without a cap.
	if len(l.sources) > 8 {
		t.Fatalf("table grew to %d", len(l.sources))
	}
	l2 := NewLimiter(LimiterConfig{FreeFailures: 3, MaxSources: 4, GlobalPerMin: 1 << 20})
	for i := 0; i < 3; i++ {
		l2.Fail("victim", now)
	}
	for i := 0; i < 20; i++ {
		l2.Fail("noise"+string(rune('a'+i)), now.Add(time.Second))
	}
	if l2.Admit("victim", now.Add(2*time.Second)).OK {
		t.Fatal("eviction lifted a lockout")
	}
}

func TestSessionLifecycle(t *testing.T) {
	s := NewSessions(SessionConfig{Idle: 10 * time.Minute, Absolute: time.Hour})
	t0 := time.Unix(5_000_000, 0)
	id, v := s.Create(t0)
	if len(id) != 43 || !validSessionID(id) || len(v.CSRF) != 43 || len(v.Tag) != 16 {
		t.Fatalf("shape: %q %+v", id, v)
	}
	if _, ok := s.Lookup(id, t0.Add(9*time.Minute), false); !ok {
		t.Fatal("live session missing")
	}
	// touch=false did not extend: 10 min after creation it is idle-expired.
	if _, ok := s.Lookup(id, t0.Add(10*time.Minute), false); ok {
		t.Fatal("idle timeout not enforced")
	}
	if s.Count() != 0 {
		t.Fatal("expired session not deleted")
	}
	// Activity extends idle but never beyond the absolute lifetime.
	id, _ = s.Create(t0)
	now := t0
	for i := 0; i < 6; i++ {
		now = now.Add(9 * time.Minute)
		if _, ok := s.Lookup(id, now, true); !ok {
			t.Fatalf("active session expired at step %d", i)
		}
	}
	if _, ok := s.Lookup(id, t0.Add(time.Hour), true); ok {
		t.Fatal("absolute lifetime not enforced")
	}
}

func TestSessionEndAndEndAll(t *testing.T) {
	s := NewSessions(SessionConfig{})
	now := time.Now()
	a, _ := s.Create(now)
	b, _ := s.Create(now)
	s.End(a)
	if _, ok := s.Lookup(a, now, false); ok {
		t.Fatal("ended session alive")
	}
	if _, ok := s.Lookup(b, now, false); !ok {
		t.Fatal("other session ended")
	}
	c, _ := s.Create(now)
	s.EndAll()
	for _, id := range []string{b, c} {
		if _, ok := s.Lookup(id, now, false); ok {
			t.Fatal("EndAll left a session")
		}
	}
	// A "restart" is a new store: nothing from the old one is valid.
	d, _ := s.Create(now)
	if _, ok := NewSessions(SessionConfig{}).Lookup(d, now, false); ok {
		t.Fatal("session survived restart")
	}
}

func TestSessionCapEvictsLeastRecentlyUsed(t *testing.T) {
	s := NewSessions(SessionConfig{Max: 3})
	t0 := time.Unix(0, 0)
	ids := []string{}
	for i := 0; i < 3; i++ {
		id, _ := s.Create(t0.Add(time.Duration(i) * time.Second))
		ids = append(ids, id)
	}
	s.Lookup(ids[0], t0.Add(5*time.Second), true) // ids[1] is now the LRU
	s.Create(t0.Add(6 * time.Second))
	if _, ok := s.Lookup(ids[1], t0.Add(7*time.Second), false); ok {
		t.Fatal("LRU session kept")
	}
	if _, ok := s.Lookup(ids[0], t0.Add(7*time.Second), false); !ok {
		t.Fatal("recently used session evicted")
	}
}

func TestSessionLookupRejectsMalformedIDs(t *testing.T) {
	s := NewSessions(SessionConfig{})
	id, _ := s.Create(time.Now())
	for _, bad := range []string{"", id[:42], id + "A", strings.Replace(id, id[:1], "+", 1), strings.Repeat("A", 43)} {
		if _, ok := s.Lookup(bad, time.Now(), false); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	ids := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, v := s.Create(time.Now())
		if ids[id] || ids[v.CSRF] {
			t.Fatal("random collision")
		}
		ids[id], ids[v.CSRF] = true, true
	}
}
