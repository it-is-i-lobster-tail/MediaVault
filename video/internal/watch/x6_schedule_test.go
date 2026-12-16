package watch

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

func TestX6NextSlotProperties(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	periods := []time.Duration{time.Minute, 7*time.Minute + 13*time.Second, time.Hour, 24 * time.Hour, 36*time.Hour + 17*time.Millisecond, 7 * 24 * time.Hour, 999999937 * time.Nanosecond * 60}
	for i := range 3000 {
		lib := fmt.Sprintf("lib-%d-%d", i, rng.Uint64())
		p := periods[rng.IntN(len(periods))]
		var now time.Time
		switch rng.IntN(4) {
		case 0:
			now = time.Unix(rng.Int64N(1<<32), rng.Int64N(1e9))
		case 1:
			now = time.Unix(-rng.Int64N(1<<31), rng.Int64N(1e9)) // before 1970
		case 2:
			now = time.Date(2026, time.Month(1+rng.IntN(12)), 1+rng.IntN(28), rng.IntN(24), rng.IntN(60), 0, 0, time.FixedZone("x", -8*3600))
		default:
			now = time.Unix(0, int64(slotOffset(lib, p))) // exactly on a slot
		}
		s := nextSlot(lib, p, now)
		if !s.After(now) || s.Sub(now) > p {
			t.Fatalf("%s %v now %v: slot %v", lib, p, now, s)
		}
		off := int64(slotOffset(lib, p))
		if off < 0 || off >= int64(p) {
			t.Fatalf("offset %d outside the period %v", off, p)
		}
		if r := ((s.UnixNano()-off)%int64(p) + int64(p)) % int64(p); r != 0 {
			t.Fatalf("%s %v now %v: slot %v is %v off the grid", lib, p, now, s, time.Duration(r))
		}
		if n := nextSlot(lib, p, s.Add(-time.Nanosecond)); !n.Equal(s) {
			t.Fatalf("a slot one ns early skips: %v vs %v", n, s)
		}
		if n := nextSlot(lib, p, s); !n.Equal(s.Add(p)) {
			t.Fatalf("slot after a slot: %v want %v", n, s.Add(p))
		}
		// DST or zone changes do not exist here: the grid is in UTC
		// instants, whatever location now carries.
		if !nextSlot(lib, p, now.UTC()).Equal(s) || !nextSlot(lib, p, now.In(time.FixedZone("y", 5*3600))).Equal(s) {
			t.Fatal("slot depends on the location")
		}
	}
}

// Slots across a spring-forward and fall-back date stay one period apart in
// real time.
func TestX6SlotsAcrossDST(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skip("no tzdata")
	}
	now := time.Date(2026, 3, 7, 0, 0, 0, 0, la)
	p := 24 * time.Hour
	prev := nextSlot("L", p, now)
	for range 10 {
		n := nextSlot("L", p, prev)
		if n.Sub(prev) != p {
			t.Fatalf("slots %v and %v are %v apart across DST", prev, n, n.Sub(prev))
		}
		prev = n
	}
}

func TestX6SlotOffsetsSpread(t *testing.T) {
	const n = 1000
	p := 24 * time.Hour
	buckets := map[int64]int{}
	worst := 0
	for i := range n {
		id := fmt.Sprintf("0b8e6f4e-%04x-4c5d-9a1b-0123456789ab", i)
		b := int64(slotOffset(id, p) / time.Minute)
		buckets[b]++
		worst = max(worst, buckets[b])
	}
	if worst > 8 {
		t.Fatalf("%d libraries share one minute of the period", worst)
	}
	// Near-identical ids do not collapse to one slot.
	seen := map[time.Duration]bool{}
	for i := range 100 {
		seen[slotOffset(fmt.Sprintf("lib%d", i), p)] = true
	}
	if len(seen) < 99 {
		t.Fatalf("only %d distinct offsets for 100 ids", len(seen))
	}
	// A changed period changes the offset's range but never overflows it.
	for _, per := range []time.Duration{time.Minute, 90 * time.Second, 25 * time.Hour} {
		if o := slotOffset("x", per); o < 0 || o >= per {
			t.Fatalf("offset %v for period %v", o, per)
		}
	}
}

func TestX6ShouldRunEdges(t *testing.T) {
	slot := time.Date(2026, 6, 1, 3, 0, 0, 0, time.UTC)
	p := 24 * time.Hour
	allow := slotAllowance(p) // 1h
	cut := slot.Add(-p + allow)
	cases := []struct {
		name string
		last time.Time
		has  bool
		want bool
	}{
		{"never scanned", time.Time{}, false, true},
		{"just before the cutoff", cut.Add(-time.Millisecond), true, true},
		{"at the cutoff", cut, true, false},
		{"a moment after the previous slot's own scan", slot.Add(-p).Add(30 * time.Second), true, true},
		{"manual scan an hour ago", slot.Add(-time.Hour), true, false},
		{"scan in the future (clock was wrong)", slot.Add(100 * 24 * time.Hour), true, true},
		{"scan a week ago", slot.Add(-7 * 24 * time.Hour), true, true},
	}
	for _, c := range cases {
		if got := shouldRun(slot, c.last.UnixMilli(), c.has, p); got != c.want {
			t.Errorf("%s: shouldRun = %v, want %v", c.name, got, c.want)
		}
	}
	// Short periods: the allowance is a tenth.
	if a := slotAllowance(time.Minute); a != 6*time.Second {
		t.Errorf("allowance %v", a)
	}
	if a := slotAllowance(30 * 24 * time.Hour); a != time.Hour {
		t.Errorf("allowance %v", a)
	}
	// An interval change (24h to 1h) re-reads the same "last": a scan 2h
	// ago no longer suppresses.
	if !shouldRun(slot, slot.Add(-2*time.Hour).UnixMilli(), true, time.Hour) {
		t.Error("a shorter period still skips")
	}
}
