package watch

import (
	"fmt"
	"testing"
	"time"
)

func TestSlotOffsetStableAndSpread(t *testing.T) {
	const period = 24 * time.Hour
	if a, b := slotOffset("lib-1", period), slotOffset("lib-1", period); a != b {
		t.Fatalf("offset not stable: %v %v", a, b)
	}
	// Libraries spread over the period: of 200, no hour holds more than a
	// fifth, and every offset is inside the period.
	byHour := map[int]int{}
	for i := range 200 {
		off := slotOffset(fmt.Sprintf("%08d-0000-4000-8000-000000000000", i), period)
		if off < 0 || off >= period {
			t.Fatalf("offset %v outside the period", off)
		}
		byHour[int(off/time.Hour)]++
	}
	for h, n := range byHour {
		if n > 40 {
			t.Errorf("hour %d holds %d of 200 libraries", h, n)
		}
	}
	if len(byHour) < 12 {
		t.Errorf("200 libraries fall into only %d hours", len(byHour))
	}
}

func TestNextSlot(t *testing.T) {
	const period = time.Hour
	lib := "0b8f3c4e-5d1a-4b7e-9c2f-1a2b3c4d5e6f"
	off := slotOffset(lib, period)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Add(off) // exactly a slot
	if got := nextSlot(lib, period, now); !got.Equal(now.Add(period)) {
		t.Fatalf("at a slot: next = %v, want %v", got, now.Add(period))
	}
	if got := nextSlot(lib, period, now.Add(-time.Nanosecond)); !got.Equal(now) {
		t.Fatalf("just before a slot: next = %v, want %v", got, now)
	}
	if got := nextSlot(lib, period, now.Add(time.Minute)); !got.Equal(now.Add(period)) {
		t.Fatalf("after a slot: next = %v", got)
	}
	// The slot depends on the library and the clock only: a restart finds
	// the same one.
	a := nextSlot(lib, period, now.Add(17*time.Minute))
	b := nextSlot(lib, period, now.Add(23*time.Minute))
	if !a.Equal(b) {
		t.Fatalf("slots moved: %v %v", a, b)
	}
	// Before the epoch too (floor, not truncation).
	old := time.Unix(-5000, 0)
	if got := nextSlot(lib, period, old); !got.After(old) || got.Sub(old) > period {
		t.Fatalf("pre-epoch next = %v for %v", got, old)
	}
}

func TestShouldRun(t *testing.T) {
	const period = 24 * time.Hour
	slot := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return slot.Add(-d).UnixMilli() }
	cases := []struct {
		name string
		last int64
		has  bool
		want bool
	}{
		{"never scanned", 0, false, true},
		{"scanned 2 days ago", ms(48 * time.Hour), true, true},
		{"scanned an hour ago", ms(time.Hour), true, false},
		{"scanned 22h ago", ms(22 * time.Hour), true, false},
		// The schedule's own scan at the previous slot started a moment
		// after it: it must not make this slot skip.
		{"own scan at the previous slot", ms(period - 2*time.Second), true, true},
		{"previous slot's scan, delayed 50 min", ms(period - 50*time.Minute), true, true},
		{"scanned 22h59m ago", ms(23*time.Hour - time.Minute), true, false},
		// A last scan after the slot is a clock error; it must not keep
		// the library from its scheduled scans until the clock catches up.
		{"last scan a year after the slot", ms(-365 * 24 * time.Hour), true, true},
		{"last scan a second after the slot", ms(-time.Second), true, true},
		{"last scan at the slot", ms(0), true, false},
	}
	for _, c := range cases {
		if got := shouldRun(slot, c.last, c.has, period); got != c.want {
			t.Errorf("%s: shouldRun = %v, want %v", c.name, got, c.want)
		}
	}
	// Short periods take a tenth of the period as the allowance.
	if got := slotAllowance(time.Minute); got != 6*time.Second {
		t.Errorf("allowance of 1m = %v", got)
	}
}
