package api_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestCtlDownload drives every `mediavaultctl download` command against the
// test server, with a play session started and stopped on the same device
// between two full fetches.
func TestCtlDownload(t *testing.T) {
	e, run := x4Ctl(t)
	must := func(args ...string) string {
		t.Helper()
		code, out, errOut := run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s\n%s", args, code, out, errOut)
		}
		return out
	}
	file := e.f.MatrixFileIDs[1]

	out := must("download", "options", e.f.MatrixID, "--media-file", file)
	for _, want := range []string{"highest", "high", "medium", "low", "encoder_unavailable", "lossless=copy"} {
		if !strings.Contains(out, want) {
			t.Errorf("options lack %q:\n%s", want, out)
		}
	}
	var d struct {
		ID    string `json:"id"`
		State string `json:"state"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal([]byte(must("download", "create", e.f.MatrixID, "--media-file", file, "--json")), &d); err != nil {
		t.Fatal(err)
	}
	if d.State != "ready" || !strings.HasPrefix(d.URL, "/api/v1/dl/"+d.ID+"/") {
		t.Fatalf("created %+v", d)
	}
	if out := must("download", "list"); !strings.Contains(out, d.ID) || !strings.Contains(out, "ready") {
		t.Errorf("list:\n%s", out)
	}
	if out := must("download", "get", d.ID); !strings.Contains(out, "ready") || !strings.Contains(out, "lossless") {
		t.Errorf("get:\n%s", out)
	}

	dir := t.TempDir()
	out = must("download", "fetch", d.ID, "--out", dir, "--no-media-check") // the fake worker serves no fMP4
	if !strings.Contains(out, "Fetched ") {
		t.Errorf("fetch:\n%s", out)
	}
	for _, f := range []string{"hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "hls/a1/0.m4s"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("not written: %s", f)
		}
	}

	// A play session on the same device, started and stopped, changes
	// nothing for the grant.
	var ps struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(must("play", e.f.MatrixID, "--media-file", file, "--json")), &ps); err != nil {
		t.Fatal(err)
	}
	must("progress", ps.ID, "2m")
	must("stop", ps.ID)
	var res struct {
		Resources int   `json:"resources"`
		Bytes     int64 `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(must("download", "fetch", d.ID, "--json", "--no-media-check")), &res); err != nil {
		t.Fatal(err)
	}
	if res.Resources < 10 || res.Bytes == 0 {
		t.Errorf("second fetch %+v", res)
	}

	if out := must("download", "renew", d.ID); !strings.Contains(out, "ready") {
		t.Errorf("renew:\n%s", out)
	}
	if out := must("download", "delete", d.ID); !strings.Contains(out, "Deleted.") {
		t.Errorf("delete:\n%s", out)
	}
	for _, args := range [][]string{{"download", "get", d.ID}, {"download", "fetch", d.ID}, {"download", "delete", d.ID}} {
		if code, _, _ := run(args...); code == 0 {
			t.Errorf("%v after delete succeeded", args)
		}
	}
	for _, args := range [][]string{
		{"download"}, {"download", "bogus"}, {"download", "create", e.f.MatrixID, "--level", "ultra"},
		{"download", "create", e.f.MatrixID, "--audio", "x"}, {"download", "create", e.f.MatrixID, "--audio-mode", "mono"},
		{"download", "create", e.f.MatrixID, "--dynamic-range", "hdr"}, {"download", "list", "--limit", "-1"},
		{"download", "get"}, {"download", "options"}, {"download", "create", e.f.MatrixID, "--device-profile", "toaster"},
	} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	// An encoded level is refused, as the server cannot encode yet.
	if code, _, errOut := run("download", "create", e.f.MatrixID, "--media-file", file, "--level", "low"); code == 0 || !strings.Contains(errOut, "download_level_unavailable") {
		t.Errorf("low: exit %d %s", code, errOut)
	}

	// Offline times: an older progress or played change is ignored.
	now := e.f.Clock.Now().UnixMilli()
	must("progress", "--item", e.f.MatrixID, "40m", "--at", strconv.FormatInt(now, 10))
	if out := must("progress", "--item", e.f.MatrixID, "20m", "--at", strconv.FormatInt(now-60_000, 10)); !strings.Contains(out, "2400000ms") {
		t.Errorf("older progress applied:\n%s", out)
	}
	must("played", e.f.MatrixID, "--at", strconv.FormatInt(now, 10))
	if out := must("unplayed", e.f.MatrixID, "--at", strconv.FormatInt(now-60_000, 10)); !strings.Contains(out, "true") {
		t.Errorf("older unplayed applied:\n%s", out)
	}
	if code, _, _ := run("favourite", e.f.MatrixID, "--at", "5"); code != 2 {
		t.Errorf("favourite --at: exit %d", code)
	}
	if code, _, _ := run("progress", "x", "1", "--at", "5"); code != 2 {
		t.Errorf("session progress --at: exit %d", code)
	}
}
