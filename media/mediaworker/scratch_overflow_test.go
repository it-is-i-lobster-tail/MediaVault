package mediaworker

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// TestScratchSizeCheckHugeCaps: caps whose sum overflows int64 must not
// pass the size check.
func TestScratchSizeCheckHugeCaps(t *testing.T) {
	for _, c := range []struct{ total, cache int64 }{
		{1 << 62, 1 << 62},
		{math.MaxInt64, math.MaxInt64},
		{math.MaxInt64 - 100, 0},
	} {
		_, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true,
			HLSTotalScratchBytes: c.total, DownloadCacheBytes: c.cache,
			scratchSize: func(string) (int64, error) { return 1 << 30, nil }})
		if !errors.Is(err, ErrScratchTooSmall) {
			t.Errorf("total %d cache %d on a 1 GiB scratch: %v, want ErrScratchTooSmall", c.total, c.cache, err)
		}
	}
}

// The refusal must not print a wrapped need: one beyond int64 is said in
// words, one that fits is the plain sum.
func TestScratchNeedWords(t *testing.T) {
	for _, c := range []struct {
		total, cache int64
		want         string
	}{
		{1 << 62, 1 << 62, "more than 9223372036854775807"},
		{math.MaxInt64, math.MaxInt64, "more than 9223372036854775807"},
		{math.MaxInt64 - 100, 0, "more than 9223372036854775807"},
		{math.MaxInt64 - ScratchMarginBytes, 0, "9223372036854775807"},
		{2 << 30, 1 << 30, "3758096384"},
	} {
		if got := scratchNeed(c.total, c.cache); got != c.want {
			t.Errorf("scratchNeed(%d, %d) = %q, want %q", c.total, c.cache, got, c.want)
		}
	}
	_, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true,
		HLSTotalScratchBytes: math.MaxInt64, DownloadCacheBytes: math.MaxInt64,
		scratchSize: func(string) (int64, error) { return 1 << 30, nil }})
	if want := "1073741824 bytes of scratch, more than 9223372036854775807 needed"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("New: %v, want an error containing %q", err, want)
	}
}
