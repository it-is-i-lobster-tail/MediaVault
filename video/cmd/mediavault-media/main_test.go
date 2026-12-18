package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
)

// TestScratchRefusalsAreOneLine: a scratch refusal exits 2 with one line
// naming the settings that fix it.
func TestScratchRefusalsAreOneLine(t *testing.T) {
	for _, c := range []struct {
		err  error
		want []string
	}{
		{mediaworker.ErrScratchNotTmpfs, []string{"MEDIAVAULT_MEDIA_SCRATCH:", "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow"}},
		{fmt.Errorf("%w: 1000 bytes of scratch, 3000 needed", mediaworker.ErrScratchTooSmall), []string{"MEDIAVAULT_MEDIA_SCRATCH:", "MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES", "MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", "MEDIAVAULT_MEDIA_SCRATCH_SIZE", "1000 bytes", "3000 needed"}},
		{fmt.Errorf("%w: 3 bytes of cache, 2 of HLS total", mediaworker.ErrCacheOverScratch), []string{"MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES:", "MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES"}},
	} {
		var out bytes.Buffer
		if code := exitCode(startupErr(c.err), &out, slog.New(slog.NewTextHandler(io.Discard, nil))); code != 2 {
			t.Errorf("%v: exit %d, want 2", c.err, code)
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "mediavault-media: ") {
			t.Errorf("%v: printed %q, want one line", c.err, out.String())
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(lines[0], w) {
				t.Errorf("%q does not name %s", lines[0], w)
			}
		}
	}
}
