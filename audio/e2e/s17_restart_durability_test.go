//go:build neptone_system

package e2e

import (
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(17, "restart_durability", serial, s17RestartDurability) }

// s17RestartDurability: SIGKILL the API while devices write and transcodes
// run. After the restart every acknowledged write is there, an in-flight
// write is applied at most once (and its idempotent replay settles it), the
// transcode cache holds no partial output, interrupted download jobs are
// requeued and finish with correct bytes, and migrations at start are
// idempotent.
func s17RestartDurability(h *harness.H) {
	t := h.T
	acct, phone := h.Listener(t, "s17", "music-main", "books-main", "lab-long")
	tablet := h.Enroll(t, acct, harness.Unique("s17-tablet"))
	retired := h.Enroll(t, acct, harness.Unique("s17-retired"))
	retired.Get(t, "/v1/me").Want(200)
	h.Revoke(t, retired.ID)
	retired.Close()
	schema := h.Op.Get(t, "/v1/admin/status").Want(200).M().N("schema")

	h.Step("empty the transcode cache (documented safe to lose) so the encodes below really run")
	h.Stop("api")
	if out, e := h.VolumeShell("transcode-cache", false, "find /v -mindepth 1 -delete"); e != nil {
		t.Fatalf("empty the transcode cache: %v %s", e, out)
	}
	h.Start("api")

	h.Step("set up: a book position, a playlist, downloads that need transcoding")
	books := mediaLegacyPages(t, phone.Client, "/v1/books", "", "books")
	book := phone.Get(t, "/v1/books/"+books[0].S("id")).Want(200).M()
	tr := book.Ms("tracks")[0]
	ppath := "/v1/me/progress/" + book.S("id")
	pos := func(ms int) map[string]any {
		return map[string]any{"track_id": tr.S("id"), "position_ms": ms, "media_revision": tr.S("media_revision"), "completed": false}
	}
	rev := phone.Put(t, ppath, pos(0), harness.IfNoneMatch("*")).Want(200).M().S("revision")
	tracks := pages(t, tablet.Client, "/v1/music/tracks?library=music-main", "tracks")
	pl := tablet.Post(t, "/v1/me/playlists", map[string]any{"name": harness.Unique("s17 list")}).Want(201).M()
	plRev := pl.S("revision")

	// lab-long first: per-account queue order decides what the workers run.
	var items []map[string]any
	for _, a := range mediaLegacyPages(t, phone.Client, "/v1/albums", "library=lab-long", "albums") {
		for _, p := range []string{"96", "160"} {
			items = append(items, map[string]any{"kind": "album", "id": a.S("id"), "profile": p})
		}
	}
	for _, a := range mediaLegacyPages(t, phone.Client, "/v1/albums", "library=music-main", "albums") {
		items = append(items, map[string]any{"kind": "album", "id": a.S("id"), "profile": "24"})
	}
	for _, b := range books {
		items = append(items, map[string]any{"kind": "book", "id": b.S("id"), "profile": "24"})
	}
	if len(items) > 100 {
		items = items[:100]
	}
	dls := phone.Post(t, "/v1/me/downloads", map[string]any{"items": items}).Want(201).M().Ms("downloads")
	h.Logf("%d downloads created", len(dls))

	h.Step("writers on two devices, then kill -9 the API mid-stream")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	ackedPos, inflightPos := 0, -1
	ackedAdds := 0
	inflightAdd := -1
	addKeys := map[int]string{}
	addRevs := map[int]string{}
	wg.Add(2)
	go func() {
		defer wg.Done()
		r := rev
		for i := 1; i < 200; i++ {
			select {
			case <-stop:
				return
			default:
			}
			res := phone.Put(t, ppath, pos(i*10), harness.IfMatch(r), harness.Timeout(5*time.Second))
			mu.Lock()
			if res.Status == 200 {
				r, ackedPos = res.M().S("revision"), i
				mu.Unlock()
			} else {
				inflightPos = i
				mu.Unlock()
				if res.Status != 0 {
					t.Errorf("progress write %d refused before the kill: %d %s", i, res.Status, res.Code())
				}
				return
			}
			time.Sleep(80 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		r := plRev
		for j := 0; j < 200; j++ {
			select {
			case <-stop:
				return
			default:
			}
			key := harness.UUID()
			mu.Lock()
			addKeys[j], addRevs[j] = key, r
			mu.Unlock()
			res := tablet.Post(t, "/v1/me/playlists/"+pl.S("id")+"/items", map[string]any{"track_ids": []string{tracks[j%len(tracks)].S("id")}},
				harness.IfMatch(r), harness.Idem(key), harness.Timeout(5*time.Second))
			mu.Lock()
			if res.Status == 200 {
				r, ackedAdds = res.M().S("revision"), j+1
				mu.Unlock()
			} else {
				inflightAdd = j
				mu.Unlock()
				if res.Status != 0 {
					t.Errorf("playlist add %d refused before the kill: %d %s", j, res.Status, res.Code())
				}
				return
			}
			time.Sleep(120 * time.Millisecond)
		}
	}()
	transcoding := false
	deadline := time.Now().Add(20 * time.Second)
	for !transcoding && time.Now().Before(deadline) {
		for _, j := range h.Op.Get(t, "/v1/admin/transcodes?state=running", harness.Quiet()).M().Ms("jobs") {
			transcoding = transcoding || (j.S("state") == "running" && j.S("profile") != "24")
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !transcoding {
		t.Errorf("no long transcode running within 20 s")
	}
	time.Sleep(500 * time.Millisecond)
	h.Kill("api")
	close(stop)
	wg.Wait()
	h.Logf("acknowledged: progress %d, playlist adds %d; in flight: progress %d, add %d", ackedPos, ackedAdds, inflightPos, inflightAdd)
	if ackedPos == 0 || ackedAdds == 0 {
		t.Fatalf("no write acknowledged before the kill (progress %d, adds %d)", ackedPos, ackedAdds)
	}
	tmpOut, _ := h.VolumeShell("transcode-cache", true, "ls -1 /v/tmp 2>/dev/null || true")
	leftover := strings.Fields(tmpOut)
	h.Logf("transcode tmp entries left by the kill: %v", leftover)

	h.Step("start: acknowledged writes are durable, in-flight writes applied at most once")
	h.Start("api")
	if p := phone.Get(t, ppath).Want(200).M(); p.N("position_ms") != float64(ackedPos*10) && p.N("position_ms") != float64((ackedPos+1)*10) {
		t.Errorf("progress after the crash %v ms; acknowledged %d ms (in flight %d ms)", p.N("position_ms"), ackedPos*10, (ackedPos+1)*10)
	}
	entries := len(tablet.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200).M().Ms("entries"))
	if entries != ackedAdds && entries != ackedAdds+1 {
		t.Errorf("playlist has %d entries after the crash; %d adds were acknowledged", entries, ackedAdds)
	}
	if inflightAdd >= 0 {
		replay := tablet.Post(t, "/v1/me/playlists/"+pl.S("id")+"/items", map[string]any{"track_ids": []string{tracks[inflightAdd%len(tracks)].S("id")}},
			harness.IfMatch(addRevs[inflightAdd]), harness.Idem(addKeys[inflightAdd]))
		h.Logf("replay of the in-flight add: %d replayed=%q", replay.Status, replay.Header.Get("Idempotent-Replayed"))
		if entries == ackedAdds+1 {
			// Applied before the kill: the replay must return the stored result.
			if replay.Status != 200 || replay.Header.Get("Idempotent-Replayed") != "true" {
				t.Errorf("replay of an add applied before the crash: %d replayed=%q %s", replay.Status, replay.Header.Get("Idempotent-Replayed"), replay.Body)
			}
		} else if replay.Status != 200 {
			t.Errorf("replay of an add lost in the crash: %d %s", replay.Status, replay.Body)
		}
		if n := len(tablet.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200).M().Ms("entries")); n != ackedAdds+1 {
			t.Errorf("after the replay the playlist has %d entries, want %d (exactly once)", n, ackedAdds+1)
		}
	}

	h.Step("the transcode cache has no partial output; interrupted jobs finish with correct bytes")
	// Requeued jobs may already be writing new temp files; the ones the
	// kill left behind must be gone.
	now, _ := h.VolumeShell("transcode-cache", true, "ls -1 /v/tmp 2>/dev/null || true")
	for _, n := range strings.Fields(now) {
		for _, old := range leftover {
			if n == old {
				t.Errorf("partial transcode output %s survived the restart", n)
			}
		}
	}
	for _, d := range dls {
		d := d
		var final harness.M
		harness.Eventually(t, 3*time.Minute, "download "+d.S("id")+" ready", func() bool {
			r := phone.Get(t, "/v1/me/downloads/"+d.S("id"), harness.Quiet())
			if r.Status != 200 {
				return false
			}
			m := r.M()
			for _, f := range m.Ms("files") {
				if f.S("state") == "failed" || f.S("state") == "stale" {
					t.Errorf("download %s file %s %s (%s) after the restart", d.S("id"), f.S("file_id"), f.S("state"), f.S("failure_code"))
					final = m
					return true
				}
			}
			if m.S("state") == "ready" {
				final = m
				return true
			}
			return false
		})
		if final != nil && final.S("state") == "ready" {
			mediaFetchFiles(t, phone.Client, final)
		}
	}

	h.Step("migrations are idempotent: init refuses an existing database; restarts keep the schema")
	h.Stop("api")
	out, e := h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "api-init")
	h.WriteArtifact("init-on-existing.log", []byte(out))
	if e == nil {
		t.Errorf("init succeeded on an existing database with the API stopped:\n%s", out)
	} else if strings.Contains(out, "resource temporarily unavailable") {
		t.Errorf("init failed on the lock although the API was stopped:\n%s", harness.Tail(out, 5))
	}
	h.Start("api")
	h.Restart("api")
	st := h.Op.Get(t, "/v1/admin/status").Want(200).M()
	if st.N("schema") != schema {
		t.Errorf("schema %v after restarts, was %v", st.N("schema"), schema)
	}
	before := phone.Get(t, ppath).Want(200)
	if before.ETag() == "" || before.M().N("position_ms") == 0 {
		t.Fatal("expected a saved position with a revision")
	}
	audio := "/v1/tracks/" + tr.S("id") + "/audio"
	for _, op := range []string{"idle kill", "graceful stop"} {
		h.Step(op + ": a second device can resume and a retired device stays denied")
		start := time.Now()
		if op == "idle kill" {
			h.Kill("api")
		} else {
			h.Stop("api")
		}
		h.Start("api")
		healthy := time.Since(start)
		reader := h.DeviceClient("second-new", tablet.Cert)
		denied := h.DeviceClient("retired-new", retired.Cert)
		after := reader.Get(t, ppath).Want(200)
		if after.ETag() != before.ETag() || after.M().N("position_ms") != before.M().N("position_ms") || after.M().S("revision") != before.M().S("revision") {
			t.Errorf("%s changed progress: %v -> %v", op, before.M(), after.M())
		}
		reader.Get(t, audio, harness.Range("bytes=0-99")).Want(206)
		h.Logf("%s health=%s fresh device audio=%s", op, healthy, time.Since(start))
		denied.Get(t, "/v1/me").WantProblem(403, "device_denied")
		denied.Get(t, audio, harness.Range("bytes=0-99")).WantProblem(403, "device_denied")
		reader.Close()
		denied.Close()
	}
	if n := metricCounter(h, "handler_panics"); n != 0 {
		t.Errorf("handler_panics = %v", n)
	}
	logs := h.ServiceLogs("api", time.Now().Add(-10*time.Minute))
	for _, bad := range []string{"database disk image is malformed", "integrity", "panic:"} {
		if strings.Contains(logs, bad) {
			t.Errorf("API log mentions %q after the crashes", bad)
		}
	}
}
