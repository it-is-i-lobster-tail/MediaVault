package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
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
		if code := exitCode(startupErr(c.err), &out, logging.Discard()); code != 2 {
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

// TestConfigErrors: every bad setting is its own line, prefixed and naming
// its variable, and the exit code is 2, as for mediavault; the log
// settings are the server's.
func TestConfigErrors(t *testing.T) {
	env := map[string]string{
		"MEDIAVAULT_MEDIA_ROOTS": "fx=" + t.TempDir(),
		"MEDIAVAULT_LOG_LEVEL":   "loud",
		"MEDIAVAULT_LOG_FORMAT":  "xml",
	}
	var stderr bytes.Buffer
	code := run(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, &stderr)
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if code != 2 || len(lines) != 2 {
		t.Fatalf("exit %d, %d lines, want 2 and 2:\n%s", code, len(lines), stderr.String())
	}
	for i, v := range []string{"MEDIAVAULT_LOG_LEVEL", "MEDIAVAULT_LOG_FORMAT"} {
		if !strings.HasPrefix(lines[i], "mediavault-media: "+v+": ") {
			t.Errorf("line %d: %q, want it to name %s", i, lines[i], v)
		}
	}
}
