package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const bulkFiles = 40

// makeBulk writes n small movies below bulkDir/dir.
func (st *stack) makeBulk(t *testing.T, dir, prefix string, n int) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(fxDir, "movies", "1917 (2019)", "1917 (2019).mkv"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("%s %03d (2000)", prefix, i)
		d := filepath.Join(st.bulkDir, dir, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		// A distinct byte tail makes every file unique without breaking the
		// container: Matroska readers ignore trailing junk after the last cluster.
		b := append(append([]byte(nil), src...), []byte(fmt.Sprintf("%s-%d", prefix, i))...)
		if err := os.WriteFile(filepath.Join(d, name+".mkv"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (st *stack) scanGet(id string) scanJSON {
	st.t.Helper()
	var s scanJSON
	st.ctlJSON("a", &s, "admin", "scan", "get", id)
	return s
}

func (st *stack) waitScan(t *testing.T, id string, d time.Duration, pred func(scanJSON) bool) scanJSON {
	t.Helper()
	deadline := time.Now().Add(d)
	var s scanJSON
	for time.Now().Before(deadline) {
		s = st.scanGet(id)
		if pred(s) {
			return s
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("scan %s did not reach the wanted state in %s: %+v", id, d, s)
	return s
}

func terminal(s scanJSON) bool {
	return s.State == "done" || s.State == "failed" || s.State == "cancelled"
}

// snapshot of everything user-visible that restarts must not change.
type snapshot struct {
	items map[string]string // id -> kind:title:library
	data  map[string]string // profile:id -> played/fav
}

func (st *stack) snapshot(t *testing.T) snapshot {
	t.Helper()
	s := snapshot{items: map[string]string{}, data: map[string]string{}}
	for _, name := range []string{"Movies", "Shows", "YouTube", "Streams"} {
		for _, it := range listAll[aItem](st, "a", "items", "--library", st.ids["lib:"+name],
			"--kind", "movie", "--kind", "series", "--kind", "channel", "--kind", "season", "--kind", "episode", "--kind", "video", "--kind", "extra") {
			s.items[it.ID] = it.Kind + ":" + it.Title + ":" + name
			s.data["a:"+it.ID] = fmt.Sprintf("p=%t,f=%t,c=%d", it.UserData.Played, it.UserData.Favourite, it.UserData.PlayCount)
		}
	}
	for _, it := range listAll[aItem](st, "b", "items", "--library", st.ids["lib:Movies"]) {
		s.data["b:"+it.ID] = fmt.Sprintf("p=%t,f=%t,c=%d", it.UserData.Played, it.UserData.Favourite, it.UserData.PlayCount)
	}
	return s
}

func diffMaps(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok {
			out = append(out, "lost "+k+" "+v)
		} else if w != v {
			out = append(out, fmt.Sprintf("changed %s: %s -> %s", k, v, w))
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			out = append(out, "new "+k+" "+v)
		}
	}
	sort.Strings(out)
	return out
}

func stepRestarts(t *testing.T, st *stack) {
	if st.ids["lib:Movies"] == "" {
		t.Skip("no libraries from step 2")
	}
	st.makeBulk(t, "bulkmovies", "Bulk Film", bulkFiles)
	var bulk libJSON
	st.ctlJSON("a", &bulk, "admin", "libraries", "create", "--name", "Bulk", "--kind", "movies", "--folder", "bulk:bulkmovies")
	st.ids["lib:Bulk"] = bulk.ID
	before := st.snapshot(t)
	t.Logf("snapshot: %d items", len(before.items))

	var interrupted string
	t.Run("SIGTERM during a scan", func(t *testing.T) {
		st.t = t
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "Bulk")
		interrupted = s.ID
		st.waitScan(t, s.ID, 20*time.Second, func(s scanJSON) bool { return s.State == "running" })
		time.Sleep(700 * time.Millisecond) // let it get into the probes
		mid := st.scanGet(s.ID)
		if terminal(mid) {
			t.Fatalf("the scan finished too quickly to interrupt (%d files): %+v", bulkFiles, mid)
		}
		d, code := st.stopServer()
		t.Logf("server exited in %s with code %d", d, code)
		if d > 10*time.Second {
			t.Errorf("shutdown took %s, want < 10s", d)
		}
		if code != 0 {
			t.Errorf("exit code %d after SIGTERM, want 0", code)
		}
		logs := st.oldServerLogs[len(st.oldServerLogs)-1]
		for _, bad := range []string{"panic", "goroutine ", "fatal error", "DATA RACE"} {
			if strings.Contains(logs, bad) {
				t.Errorf("server log contains %q on shutdown", bad)
			}
		}
		if !strings.Contains(logs, "shutting down") {
			t.Errorf("no shutdown message in the log")
		}
	})

	t.Run("restart", func(t *testing.T) {
		st.t = t
		st.startServer()
		logs := st.server.log.String()
		if strings.Contains(logs, "setup_code") || strings.Contains(logs, "NO ADMIN") {
			t.Errorf("a setup code was issued although an admin exists:\n%s", tail(logs, 600))
		}
		// A graceful SIGTERM cancels the running scan itself, so the
		// startup sweep for crashed scans has nothing to do.
		s := st.scanGet(interrupted)
		if (s.State != "cancelled" && s.State != "failed") || s.Error == "" {
			t.Errorf("scan interrupted by SIGTERM: state=%s error=%q, want cancelled or failed with an error", s.State, s.Error)
		}
		t.Logf("scan interrupted by SIGTERM ends %s %q", s.State, s.Error)
		// Tokens survive a server restart.
		if r := st.ctl("a", "whoami"); r.code != 0 {
			t.Errorf("A is signed out after the restart: %s", r)
		}
	})

	t.Run("rescan after restart", func(t *testing.T) {
		st.t = t
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Movies")
		if s.State != "done" || s.FilesChanged != 0 || s.FilesAdded != 0 || s.FilesRemoved != 0 || s.ItemsAdded != 0 || s.ItemsRemoved != 0 {
			t.Errorf("rescan of an unchanged library: %+v", s)
		}
		t0 := time.Now()
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Bulk")
		t.Logf("full Bulk scan after the interruption: %s, %+v", time.Since(t0).Round(time.Millisecond), s)
		if s.State != "done" {
			t.Errorf("new scan after an interrupted one: %+v", s)
		}
		n := len(listAll[aItem](st, "a", "items", "--library", st.ids["lib:Bulk"]))
		if n != bulkFiles {
			t.Errorf("Bulk has %d movies, want %d (the interrupted scan left duplicates or gaps)", n, bulkFiles)
		}
		after := st.snapshot(t)
		for k := range after.items {
			if strings.HasSuffix(after.items[k], ":Bulk") {
				delete(after.items, k)
				delete(after.data, "a:"+k)
			}
		}
		if d := diffMaps(before.items, after.items); len(d) > 0 {
			t.Errorf("item ids changed across restart and rescan:\n  %s", strings.Join(d, "\n  "))
		}
		if d := diffMaps(before.data, after.data); len(d) > 0 {
			t.Errorf("user data changed across restart and rescan:\n  %s", strings.Join(d, "\n  "))
		}
	})

	t.Run("SIGKILL during a scan", func(t *testing.T) {
		st.t = t
		st.makeBulk(t, "bulk3", "Third Film", bulkFiles)
		var l3 libJSON
		st.ctlJSON("a", &l3, "admin", "libraries", "create", "--name", "Bulk3", "--kind", "movies", "--folder", "bulk:bulk3")
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "Bulk3")
		st.waitScan(t, s.ID, 20*time.Second, func(s scanJSON) bool { return s.State == "running" })
		time.Sleep(500 * time.Millisecond)
		st.server.kill()
		st.oldServerLogs = append(st.oldServerLogs, st.server.log.String())
		st.server = nil
		st.startServer()
		logs := st.server.log.String()
		if strings.Contains(logs, "setup_code") || strings.Contains(logs, "NO ADMIN") {
			t.Errorf("a setup code was issued after a crash although an admin exists")
		}
		if !strings.Contains(logs, "marked scans interrupted") {
			t.Errorf("no warning about the crashed scan in the log:\n%s", tail(logs, 800))
		}
		end := st.scanGet(s.ID)
		if end.State != "failed" || end.Error == "" {
			t.Errorf("scan after a crash: state=%s error=%q, want failed with an error", end.State, end.Error)
		}
		t.Logf("scan after SIGKILL ends %s %q", end.State, end.Error)
		// A new scan can start (no stuck queue entry) and the library can go.
		st.ctlJSON("a", &s, "admin", "scan", "start", "Bulk3")
		st.mustCtl("a", "admin", "scan", "cancel", s.ID)
		st.waitScan(t, s.ID, 20*time.Second, terminal)
		if r := st.ctl("a", "admin", "libraries", "delete", "Bulk3"); r.code != 0 {
			t.Errorf("delete library: %s", r)
		}
	})

	t.Run("worker killed mid-scan", func(t *testing.T) {
		st.t = t
		st.makeBulk(t, "bulk2", "Second Film", bulkFiles)
		var l2 libJSON
		st.ctlJSON("a", &l2, "admin", "libraries", "create", "--name", "Bulk2", "--kind", "movies", "--folder", "bulk:bulk2")
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "Bulk2")
		st.waitScan(t, s.ID, 20*time.Second, func(s scanJSON) bool { return s.State == "running" })
		time.Sleep(700 * time.Millisecond)
		if terminal(st.scanGet(s.ID)) {
			t.Fatalf("scan finished before the worker could be killed")
		}
		st.stopWorker(true)
		end := st.waitScan(t, s.ID, 90*time.Second, terminal)
		t.Logf("scan after the worker died: state=%s error=%q seen=%d added=%d", end.State, end.Error, end.FilesSeen, end.FilesAdded)
		if end.State != "failed" {
			t.Errorf("scan state %q after the worker died, want failed", end.State)
		}
		low := strings.ToLower(end.Error)
		if end.State == "failed" && !(strings.Contains(low, "worker") || strings.Contains(low, "media")) {
			t.Errorf("failed scan's error does not say the worker is the problem: %q", end.Error)
		}
		st.startWorker()
		// The server notices the worker is back on its own.
		var status struct {
			Worker struct {
				Reachable bool   `json:"reachable"`
				Error     string `json:"error"`
			} `json:"worker"`
		}
		st.ctlJSON("a", &status, "admin", "status")
		if !status.Worker.Reachable {
			t.Errorf("worker restarted but status says unreachable: %s", status.Worker.Error)
		}
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Bulk2")
		if s.State != "done" {
			t.Errorf("scan after the worker came back: %+v", s)
		}
		if n := len(listAll[aItem](st, "a", "items", "--library", l2.ID)); n != bulkFiles {
			t.Errorf("Bulk2 has %d movies, want %d", n, bulkFiles)
		}
	})

	t.Run("server with the worker down", func(t *testing.T) {
		st.t = t
		d, code := st.stopServer()
		if d > 10*time.Second || code != 0 {
			t.Errorf("idle shutdown: %s, code %d", d, code)
		}
		st.stopWorker(false)
		st.startServer()
		out := st.mustCtl("a", "items", "--library", "Movies").out
		if !strings.Contains(out, "The Matrix") {
			t.Errorf("browse with the worker down: %s", out)
		}
		if r := st.ctl("a", "check", "access"); r.code == 0 {
			// A is admin: must refuse; irrelevant here
			t.Logf("unexpected: check access as admin passed")
		}
		var status struct {
			Worker struct {
				Reachable bool   `json:"reachable"`
				Error     string `json:"error"`
			} `json:"worker"`
		}
		st.ctlJSON("a", &status, "admin", "status")
		if status.Worker.Reachable || status.Worker.Error == "" {
			t.Errorf("status with the worker down: %+v", status.Worker)
		}
		t.Logf("worker error shown to the admin: %q", status.Worker.Error)
		if r := st.mustCtl("a", "admin", "status"); !strings.Contains(r.out, "unreachable") {
			t.Errorf("text status does not say unreachable: %s", r.out)
		}
		// Artwork already made is still served without the worker.
		w := st.world
		if w != nil {
			for _, it := range w.items["Movies"] {
				if d := w.detail[it.ID]; d.Artwork.Thumb != nil {
					if r := st.apiAs("a", "GET", "/api/v1/artwork/"+d.Artwork.Thumb.ID+"/small", nil); r.status != 200 {
						t.Errorf("artwork with the worker down: %d", r.status)
					}
					break
				}
			}
		}
		st.startWorker()
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Movies")
		if s.State != "done" {
			t.Errorf("scan after the worker returned: %+v", s)
		}
	})
}
