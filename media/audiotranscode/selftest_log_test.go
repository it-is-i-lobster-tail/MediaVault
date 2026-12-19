package audiotranscode

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/mediatest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// A self-test that cannot make its temporary directory is logged without
// the directory's path: the error quotes it.
func TestSelfTestFailureLogsNoPath(t *testing.T) {
	bin, probe := mediatest.Tools(t)
	gone := filepath.Join(t.TempDir(), "gone tmp dir")
	t.Setenv("TMPDIR", gone)
	var buf bytes.Buffer
	app := &audiocore.App{Log: logging.New(&buf, slog.LevelDebug, "json", "test")}
	svc, e := New(app, Settings{CacheDir: t.TempDir(), FFmpeg: bin, FFprobe: probe}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer svc.Close()
	out := buf.String()
	if !strings.Contains(out, "transcode_self_test_failed") {
		t.Fatalf("no self-test failure logged:\n%s", out)
	}
	if strings.Contains(out, gone) || strings.Contains(out, "gone tmp dir") {
		t.Errorf("the log names the temporary directory:\n%s", out)
	}
	// The failure did quote it: only the log line drops it.
	if !strings.Contains(svc.EncErr, "gone tmp dir") {
		t.Errorf("EncErr %q does not come from the temporary directory", svc.EncErr)
	}
}
