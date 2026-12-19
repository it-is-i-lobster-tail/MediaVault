package mediaworker

import (
	"math"
	"testing"
)

// TestRoomChecksAtTheBound: the total-cap and cache-room checks are exact
// at their bound, and a cap at the top of int64 does not wrap them.
func TestRoomChecksAtTheBound(t *testing.T) {
	e := newEnv(t, nil)
	m := e.srv.hls
	for _, c := range []struct {
		cap, used, size int64
		want            bool
	}{
		{1000, 400, 600, true},
		{1000, 400, 601, false},
		{1000, 0, 0, true},
		{1000, 1000, 0, true},
		{1000, 1000, 1, false},
		{math.MaxInt64, 0, math.MaxInt64, true},
		{math.MaxInt64, 1, math.MaxInt64, false},
		{math.MaxInt64, math.MaxInt64 - 5, 5, true},
		{math.MaxInt64, math.MaxInt64 - 5, 6, false},
	} {
		m.s.cfg.HLSTotalScratchBytes = c.cap
		m.total.Store(c.used)
		if got := m.fits(c.size); got != c.want {
			t.Errorf("fits(%d) with cap %d, used %d = %v, want %v", c.size, c.cap, c.used, got, c.want)
		}
	}
	m.total.Store(0)

	// maxSeg 400 with no transcode plan: need is max(400, min(0, 500)) = 400.
	j := &hlsJob{m: m}
	j.maxSeg = 400
	for _, c := range []struct {
		cache, used, jobBytes int64
		want                  bool
	}{
		{1000, 600, 600, true},
		{1000, 601, 0, false},
		{1000, 0, 601, false},
		{1000, 0, 600, true},
		{math.MaxInt64, 0, 0, true},
		{math.MaxInt64, math.MaxInt64 - 400, 0, true},
		{math.MaxInt64, math.MaxInt64 - 399, 0, false},
		{math.MaxInt64, 0, math.MaxInt64 - 399, false},
	} {
		m.s.cfg.DownloadCacheBytes = c.cache
		m.cache.Store(c.used)
		j.bytes = c.jobBytes
		if got := j.roomLocked(); got != c.want {
			t.Errorf("roomLocked with cache %d, used %d, job %d = %v, want %v", c.cache, c.used, c.jobBytes, got, c.want)
		}
	}
}
