//go:build neptone_system

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(18, "backup_restore", serial, s18BackupRestore) }

var snapRE = regexp.MustCompile(`^snapshot-\d{8}T\d{6}\.\d{9}Z$`)

// s18Snapshots lists snapshot directories in the backup volume, oldest first.
func s18Snapshots(h *harness.H) []string {
	out, e := h.VolumeShell("backup", true, "ls -1 /v")
	if e != nil {
		h.T.Fatalf("list backups: %v %s", e, out)
	}
	var snaps []string
	for _, l := range strings.Fields(out) {
		if snapRE.MatchString(l) {
			snaps = append(snaps, l)
		}
	}
	sort.Strings(snaps)
	return snaps
}

// s18BackupRestore: the documented restore (stop the API, copy the snapshot
// database and podcast media into clean state, recover offline, start)
// brings back data only after new authorization. The original state is
// preserved and put back at the end.
func s18BackupRestore(h *harness.H) {
	t := h.T
	acct, d1 := h.Listener(t, "s18", "books-main", "music-main", "podcasts")
	d2 := h.Enroll(t, acct, harness.Unique("s18-tablet"))

	h.Step("state before the snapshot: progress, bookmark, playlist")
	books := mediaLegacyPages(t, d1.Client, "/v1/books", "", "books")
	if len(books) == 0 {
		t.Fatal("no books")
	}
	book := d1.Get(t, "/v1/books/"+books[0].S("id")).Want(200).M()
	tr := book.Ms("tracks")[0]
	ppath := "/v1/me/progress/" + book.S("id")
	pos := func(ms int) map[string]any {
		return map[string]any{"track_id": tr.S("id"), "position_ms": ms, "media_revision": tr.S("media_revision"), "completed": false}
	}
	rev1 := d1.Put(t, ppath, pos(1500), harness.IfNoneMatch("*")).Want(200).M().S("revision")
	bm1 := d1.Post(t, "/v1/me/bookmarks", map[string]any{"book_id": book.S("id"), "track_id": tr.S("id"), "position_ms": 1000, "media_revision": tr.S("media_revision"), "label": "before snapshot"}).Want(201).M().S("id")
	tracks := pages(t, d1.Client, "/v1/music/tracks?library=music-main", "tracks")
	if len(tracks) < 2 {
		t.Fatalf("music-main has %d tracks", len(tracks))
	}
	pl := d1.Post(t, "/v1/me/playlists", map[string]any{"name": harness.Unique("s18 list"), "track_ids": []string{tracks[0].S("id"), tracks[1].S("id")}}).Want(201).M()
	var episode harness.M
	if shows := d1.Get(t, "/v1/shows").Want(200).M().Ms("shows"); len(shows) > 0 {
		eps := d1.Get(t, "/v1/shows/"+shows[0].S("id")+"/episodes").Want(200).M().Ms("episodes")
		for _, e := range eps {
			if e.S("availability") == "available" {
				episode = e
				break
			}
		}
	}

	h.Step("a restart takes a startup snapshot: consistent database, manifest checksum")
	before := s18Snapshots(h)
	h.Restart("api")
	var snap string
	harness.Eventually(t, time.Minute, "a new snapshot after the restart", func() bool {
		s := s18Snapshots(h)
		if len(s) > len(before) {
			snap = s[len(s)-1]
			return true
		}
		return false
	})
	check, e := h.VolumeShell("backup", true, fmt.Sprintf("cd /v/%s && cat manifest.json && echo && sha256sum neptone.db && ls -1", snap))
	if e != nil {
		t.Fatalf("read snapshot %s: %v %s", snap, e, check)
	}
	h.WriteArtifact("snapshot.txt", []byte(check))
	lines := strings.SplitN(check, "\n", 2)
	var manifest map[string]any
	if e := json.Unmarshal([]byte(lines[0]), &manifest); e != nil {
		t.Fatalf("manifest.json: %v", e)
	}
	if sum, _ := manifest["sha256"].(string); sum == "" || !strings.Contains(lines[1], sum+"  neptone.db") {
		t.Errorf("manifest sha256 %q does not match the snapshot database:\n%s", sum, lines[1])
	}
	if manifest["requires_operator_recovery"] != true {
		t.Fatal("snapshot missing recovery requirement")
	}
	if _, ok := manifest["podcast_blobs"]; !ok {
		t.Errorf("manifest has no podcast_blobs member: %v", keys(manifest))
	}
	if age := h.Op.Get(t, "/v1/admin/status").Want(200).M(); age.IsNull("backup_age_seconds") || age.N("backup_age_seconds") > 120 {
		t.Errorf("backup_age_seconds after a fresh snapshot: %v", age.O("")["backup_age_seconds"])
	}

	h.Step("after the snapshot: revoke the tablet, enroll a laptop, write more state (these are lost on restore)")
	h.Revoke(t, d2.ID)
	d2.Get(t, "/v1/me").WantProblem(403, "device_denied")
	d3 := h.Enroll(t, acct, harness.Unique("s18-laptop"))
	d3.Get(t, "/v1/me").Want(200)
	d1.Put(t, ppath, pos(2500), harness.IfMatch(rev1)).Want(200) // books are at least 3 s long
	bm2 := d1.Post(t, "/v1/me/bookmarks", map[string]any{"book_id": book.S("id"), "track_id": tr.S("id"), "position_ms": 2000, "media_revision": tr.S("media_revision"), "label": "after snapshot"}).Want(201).M().S("id")

	h.Step("stop the API; preserve the current state; restore the snapshot into the state volume")
	h.Stop("api")
	restore := fmt.Sprintf(`
rm -rf /backup/s18-preserved && mkdir -p /backup/s18-preserved/state /backup/s18-preserved/podcast-store
cp -a /state/. /backup/s18-preserved/state/
cp -a /store/. /backup/s18-preserved/podcast-store/
find /state -mindepth 1 -delete
cp /backup/%[1]s/neptone.db /state/neptone.db
chown 65532:65532 /state/neptone.db && chmod 0600 /state/neptone.db
if [ -d /backup/%[1]s/podcast-media ]; then cp -a /backup/%[1]s/podcast-media/. /store/; chown -R 65532:65532 /store; fi
ls -la /state`, snap)
	out, e := h.VolumesShell(map[string]string{"state": "/state", "backup": "/backup", "podcast-store": "/store"}, restore)
	h.WriteArtifact("restore.log", []byte(out))
	if e != nil {
		t.Fatalf("restore: %v\n%s", e, out)
	}
	// PostgreSQL backups are standalone quarantined SQLite snapshots. Switch
	// the disposable, stopped API to the recovered copy, preserving its
	// original database so the second half tests a return to the live state.
	var original []byte
	if strings.Contains(h.Env.ComposeExtra, "e2e-postgresql.compose.yaml") {
		path := filepath.Join(h.Env.Out, "config", "api.json")
		original, e = os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		var config map[string]json.RawMessage
		if e = json.Unmarshal(original, &config); e != nil {
			t.Fatal(e)
		}
		delete(config, "storage")
		sqlite, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if e = os.WriteFile(path, sqlite, 0600); e != nil {
			t.Fatal(e)
		}
	}
	putBack := false
	defer func() {
		if !putBack {
			s18PutBack(h, original)
		}
	}()

	h.Step("the snapshot refuses to serve before offline recovery")
	if out, err := h.Compose(ctxTimeout(30*time.Second), "run", "--rm", "--no-deps", "-T", "api", "serve"); err == nil || !strings.Contains(out, "snapshot requires offline recover-operator") {
		t.Fatalf("restored service failed to enforce quarantine: %v %s", err, out)
	}

	h.Step("reconcile wholesale: recover-operator -disable-existing with a new operator key")
	uri := "urn:neptone:operator:" + harness.Unique("s18-recovered")
	opCert, fp := mintCert(h, "operator", "mldsa65", uri, -time.Hour, 24*time.Hour)
	enrDir := filepath.Join(h.Env.Work, "s18-recovery")
	_ = os.MkdirAll(enrDir, 0o755)
	enr, _ := json.Marshal(map[string]string{"uri": uri, "fingerprint": fp, "account_id": "recovered-operator", "role": "operator"})
	if e := os.WriteFile(filepath.Join(enrDir, "operator.json"), enr, 0o644); e != nil {
		t.Fatal(e)
	}
	if out, e := h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "api", "recover-operator", "-enrollment", "/nonexistent.json"); e == nil {
		t.Errorf("recover-operator without -disable-existing succeeded:\n%s", out)
	}
	out, e = h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "-v", enrDir+":/recover:ro", "api",
		"recover-operator", "-enrollment", "/recover/operator.json", "-disable-existing")
	h.WriteArtifact("recover-operator.log", []byte(out))
	if e != nil {
		t.Fatalf("recover-operator: %v\n%s", e, out)
	}
	h.MustCompose(2*time.Minute, "up", "-d", "--no-deps", "api")
	newOp := h.DeviceClient("recovered-op", opCert)
	harness.Eventually(t, 2*time.Minute, "API up with the recovered operator", func() bool {
		return newOp.Get(t, "/v1/admin/status", harness.Quiet(), harness.Timeout(5*time.Second)).Status == 200
	})
	if me := newOp.Get(t, "/v1/me").Want(200).M(); me.S("role") != "operator" || me.S("account.id") != "recovered-operator" {
		t.Errorf("recovered operator /v1/me: %v", me)
	}
	h.Op.Get(t, "/v1/me").WantProblem(403, "device_denied")
	d1.Get(t, "/v1/me").WantProblem(403, "device_denied")
	d2.Get(t, "/v1/me").WantProblem(403, "device_denied")
	d3.Get(t, "/v1/me").WantProblem(403, "device_denied")
	if a := newOp.Get(t, "/v1/admin/accounts/"+acct).Want(200).M(); len(a.L("account.libraries")) != 0 {
		t.Errorf("grants survived recover-operator: %v", a.L("account.libraries"))
	}
	actors := map[string]bool{}
	for _, en := range newOp.Get(t, "/v1/admin/audit?limit=50").Want(200).M().Ms("entries") {
		if en.S("actor") == "offline" {
			actors[en.S("operation")] = true
		}
	}
	h.Logf("offline audit operations after recovery: %v", keys(actors))
	if !actors["restore-disable-devices-and-grants"] {
		t.Errorf("recover-operator left no offline audit entry")
	}

	h.Step("regrant the libraries and verify the snapshot with a newly authorized device")
	newOp.Put(t, "/v1/admin/accounts/"+acct+"/grants", map[string]any{"libraries": []string{"books-main", "music-main", "podcasts"}}).Want(200)
	label := harness.Unique("s18-fresh")
	var invitation harness.Enrollment
	newOp.Post(t, "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": label}).Want(201).Decode(&invitation)
	reader := h.Redeem(t, invitation.QRPayload, label)
	d2.Get(t, "/v1/me").WantProblem(403, "device_denied")
	reader.Get(t, "/v1/me").Want(200)
	if p := reader.Get(t, ppath).Want(200).M(); p.N("position_ms") != 1500 || p.S("revision") != rev1 {
		t.Errorf("restored progress %v, want 1500 at %s (the 2500 write came after the snapshot)", p, rev1)
	}
	marks := map[string]bool{}
	for _, b := range reader.Get(t, "/v1/me/bookmarks").Want(200).M().Ms("bookmarks") {
		marks[b.S("id")] = true
	}
	if !marks[bm1] || marks[bm2] {
		t.Errorf("restored bookmarks %v: want %s and not %s", keys(marks), bm1, bm2)
	}
	if p := reader.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200).M(); p.S("revision") != pl.S("revision") || len(p.Ms("entries")) != 2 {
		t.Errorf("restored playlist %v, want revision %s with 2 entries", p, pl.S("revision"))
	}
	mediaCheckOriginal(t, reader.Client, "/v1/tracks/"+tr.S("id")+"/audio", tr.S("media_revision"), "")
	if episode != nil {
		reader.Get(t, "/v1/episodes/"+episode.S("id")+"/audio", harness.Range("bytes=0-99")).Want(206)
	} else {
		h.Logf("no available episode to check after the restore")
	}

	putBack = true
	s18PutBack(h, original)
	h.Step("the preserved state is back: later writes and the later device return, the revocation holds")
	if p := d1.Get(t, ppath).Want(200).M(); p.N("position_ms") != 2500 {
		t.Errorf("progress after putting the original state back: %v", p)
	}
	d3.Get(t, "/v1/me").Want(200)
	d2.Get(t, "/v1/me").WantProblem(403, "device_denied")
	if r := newOp.Get(t, "/v1/me"); r.Status == 200 {
		t.Errorf("the recovery operator works on the original state")
	}
}

// s18PutBack restores the state preserved before the restore so the rest of
// the run continues with the original operator and devices.
func s18PutBack(h *harness.H, original []byte) {
	t := h.T
	h.Step("put the preserved original state back")
	_, _ = h.Compose(context.Background(), "stop", "api")
	out, e := h.VolumesShell(map[string]string{"state": "/state", "backup": "/backup", "podcast-store": "/store"}, `
test -d /backup/s18-preserved/state
find /state -mindepth 1 -delete
cp -a /backup/s18-preserved/state/. /state/
find /store -mindepth 1 -delete
cp -a /backup/s18-preserved/podcast-store/. /store/
rm -rf /backup/s18-preserved`)
	if e != nil {
		t.Fatalf("put back the preserved state: %v\n%s", e, out)
	}
	if original != nil {
		if err := os.WriteFile(filepath.Join(h.Env.Out, "config", "api.json"), original, 0600); err != nil {
			t.Fatal(err)
		}
	}
	h.Start("api")
	h.Op.Get(t, "/v1/me").Want(200)
}
