package watch

import (
	"hash/fnv"
	"time"
)

// Scheduled scans. Each library is scanned every period at a fixed slot:
// the unix epoch plus a stable per-library offset (a hash of its id modulo
// the period) plus whole periods, so libraries do not all start together
// and a restart does not move a library's slot. At its slot a library is
// skipped when a scan of it ran within the period, read from the stored
// scans (done, queued or running ones), so the rule holds across restarts.

// slotOffset is lib's stable offset within the period.
func slotOffset(lib string, period time.Duration) time.Duration {
	h := fnv.New64a()
	h.Write([]byte(lib))
	return time.Duration(h.Sum64() % uint64(period))
}

// nextSlot is lib's first slot strictly after now.
func nextSlot(lib string, period time.Duration, now time.Time) time.Time {
	off := slotOffset(lib, period)
	since := now.UnixNano() - int64(off)
	k := since / int64(period)
	if since < 0 && since%int64(period) != 0 {
		k-- // floor division
	}
	slot := time.Unix(0, (k+1)*int64(period)+int64(off))
	if !slot.After(now) {
		slot = slot.Add(period)
	}
	return slot
}

// slotAllowance is how much of the period before a slot does not count as
// "within the period": the schedule's own scan at the previous slot starts
// a moment after that slot, and must not make the next one skip. A tenth
// of the period, at most an hour.
func slotAllowance(period time.Duration) time.Duration {
	return min(period/10, time.Hour)
}

// shouldRun decides a slot: run unless the library's newest scan that ran
// (lastMs, unix ms; has is false for a library never scanned) started
// within the period before the slot, less the allowance. A last scan after
// the slot is a clock error (the clock was set back, or a scan was
// recorded under a wrong one): it is not within the period, or one bad
// timestamp would stop the library's scheduled scans until the clock
// caught up with it.
func shouldRun(slot time.Time, lastMs int64, has bool, period time.Duration) bool {
	if !has {
		return true
	}
	last := time.UnixMilli(lastMs)
	if last.After(slot) {
		return true
	}
	cutoff := slot.Add(-period + slotAllowance(period))
	return last.Before(cutoff)
}
