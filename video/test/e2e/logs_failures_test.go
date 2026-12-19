package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestForcedFailureLogs makes the library fail the ways whose error text
// quotes a path (a corrupt file, a file gone under a play session, a
// symlink to nowhere, a directory that became a file, a root that moved) at
// debug level, and finds neither the files' titles nor any path of the
// library in a single log line. The fixture run does not fail enough.
func TestForcedFailureLogs(t *testing.T) {
	skipIfNeeded(t)
	t.Setenv("E2E_LOG_LEVEL", "debug")
	st := newStack(t)
	st.startWorker()
	st.startServer()

	code := ""
	if m := setupCodeRE.FindStringSubmatch(st.server.log.String()); m != nil {
		code = m[1]
	}
	if code == "" {
		t.Fatalf("no setup code:\n%s", st.server.log.String())
	}
	if r := st.login("a", "sub-alice", "Alice Admin", "alice laptop"); r.code != 0 {
		t.Fatalf("login: %s", r)
	}
	st.mustCtl("a", "setup", "claim", code)

	root := filepath.Join(st.bulkDir, "forced")
	good := filepath.Join(root, "Zqxjv Good (1999)", "Zqxjv Good (1999).mkv")
	src, err := os.ReadFile(filepath.Join(fxDir, "codecs", "audio_ac3_51.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(p string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(good, src)
	hevcSrc, err := os.ReadFile(filepath.Join(fxDir, "codecs", "hevc_8bit.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	hevc := filepath.Join(root, "Zqxjv Hevc (2004)", "Zqxjv Hevc (2004).mp4")
	put(hevc, hevcSrc)
	put(filepath.Join(root, "Zqxjv Trunc (2001)", "Zqxjv Trunc (2001).mp4"), src[:3000])
	put(filepath.Join(root, "Zqxjv Junk (2002)", "Zqxjv Junk (2002).mkv"), []byte(strings.Repeat("Zqxjv junk ", 500)))
	if err := os.MkdirAll(filepath.Join(root, "Zqxjv Link (2003)"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/Zqxjv", filepath.Join(root, "Zqxjv Link (2003)", "Zqxjv Link (2003).mkv")); err != nil {
		t.Fatal(err)
	}

	var lib libJSON
	st.ctlJSON("a", &lib, "admin", "libraries", "create", "--name", "Forced", "--kind", "movies", "--folder", "bulk:forced")
	st.mustCtl("a", "admin", "users", "set-libraries", "--all", mustMe(t, st).ID)
	scan := func() scanJSON {
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "--force", "Forced")
		return s
	}
	t.Logf("first scan: %+v", scan().State)

	var items pageOf[aItem]
	st.ctlJSON("a", &items, "items", "--library", lib.ID)
	var goodID, hevcID string
	for _, it := range items.Items {
		if strings.Contains(it.Title, "Good") {
			goodID = it.ID
		}
		if strings.Contains(it.Title, "Hevc") {
			hevcID = it.ID
		}
	}
	if goodID == "" {
		t.Fatalf("the good film is not an item: %+v", items.Items)
	}
	// One device has one play session, so each is made, fetched and cut in
	// turn on its own device profile's session.
	hls := st.play("a", goodID, "--device-profile", "limited")
	t.Logf("session: %s", hls.Mode)
	if hls.Mode != "hls" {
		t.Fatalf("want an hls session to fail, got %s", hls.Mode)
	}
	direct := hls
	t.Logf("fetch: %d", st.ctl("a", "play", "fetch", hls.ID).code)
	// The file is cut short under both sessions, then rescanned (a probe of
	// a corrupt file), then gone, then a directory in its place.
	put(good, src[:2500])
	for _, id := range []string{direct.ID} {
		t.Logf("fetch after cut: %d", st.ctl("a", "play", "fetch", id).code)
	}
	scan()
	tc := st.play("a", hevcID, "--device-profile", "h264-1080")
	t.Logf("transcode session: %s", tc.Mode)
	// A download grant on the same file, which then goes under it.
	var grant struct {
		ID string `json:"id"`
	}
	if r := st.ctl("a", "--json", "download", "create", hevcID); r.code == 0 {
		_ = json.Unmarshal([]byte(r.out), &grant)
	} else {
		t.Logf("download create: %s", r)
	}
	put(hevc, hevcSrc[:len(hevcSrc)/3])
	if grant.ID != "" {
		t.Logf("download fetch of the cut file: %d", st.ctl("a", "download", "fetch", grant.ID).code)
	}
	t.Logf("transcode fetch of the cut file: %d", st.ctl("a", "play", "fetch", tc.ID).code)
	os.Remove(hevc)
	if grant.ID != "" {
		t.Logf("download fetch of the removed file: %d", st.ctl("a", "download", "fetch", grant.ID).code)
		t.Logf("download list: %d", st.ctl("a", "download", "list").code)
	}
	t.Logf("transcode fetch of the removed file: %d", st.ctl("a", "play", "fetch", tc.ID).code)
	t.Logf("play of the cut file: %d", st.ctl("a", "play", goodID).code)
	os.Remove(good)
	for _, id := range []string{direct.ID} {
		t.Logf("fetch after removal: %d", st.ctl("a", "play", "fetch", id).code)
	}
	scan()
	scan()
	if err := os.MkdirAll(good, 0o755); err != nil {
		t.Fatal(err)
	}
	scan()
	// A directory that became a file, and the root itself moving away.
	trunc := filepath.Join(root, "Zqxjv Trunc (2001)")
	os.RemoveAll(trunc)
	put(trunc, []byte("Zqxjv"))
	scan()
	moved := root + "-away"
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	scan()
	if err := os.Rename(moved, root); err != nil {
		t.Fatal(err)
	}
	scan()

	logs := []logSrc{{"server", st.allServerLogs(), "mediavault"}, {"worker", st.worker.log.String(), "mediavault-media"}}
	failed := 0
	for _, s := range logs {
		for _, l := range strings.Split(s.text, "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) != nil {
				continue
			}
			if lv := m["level"]; lv == "WARN" || lv == "ERROR" {
				failed++
			}
			for _, bad := range []string{"Zqxjv", st.bulkDir + "/", "/nonexistent", "/forced"} {
				if strings.Contains(l, bad) {
					t.Errorf("%s log line (%q) holds %q", s.name, m["msg"], bad)
				}
			}
		}
	}
	if failed < 3 {
		t.Errorf("only %d WARN or ERROR lines: the failures did not happen", failed)
	}
	t.Logf("%d WARN/ERROR lines checked", failed)
	if d := os.Getenv("E2E_LOG_DUMP"); d != "" {
		for _, s := range logs {
			_ = os.WriteFile(filepath.Join(d, "forced-"+s.name+".log"), []byte(s.text), 0o600)
		}
	}
}

func mustMe(t *testing.T, st *stack) user {
	t.Helper()
	var me user
	st.ctlJSON("a", &me, "whoami")
	return me
}
