//go:build neptone_system

package e2e

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(24, "soak", serial, s24Soak) }

type s24Stats struct {
	mu       sync.Mutex
	byStatus map[int]int
	bad      []string
	ops      atomic.Int64
}

func (s *s24Stats) note(r *harness.Resp) {
	s.ops.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byStatus[r.Status]++
	if r.Status == 0 || r.Status >= 500 || r.Status == 429 {
		if len(s.bad) < 20 {
			s.bad = append(s.bad, fmt.Sprintf("%s %s -> %d %s %v", r.Method, r.Path, r.Status, r.Code(), r.Err))
		}
	}
}

type s24Sample struct {
	at       time.Duration
	mem      int64
	fds, thr int
	ffmpeg   int
}

// s24Soak: mixed concurrent clients of all three media kinds for
// E2E_SOAK (60 s default, 10 min with E2E_FULL=1), with a rescan and a
// podcast collector run in the middle. No 5xx, no panics, no resource
// growth.
func s24Soak(h *harness.H) {
	t := h.T
	dur := h.Env.Soak
	memBound := int64(512) << 20
	if v, e := strconv.Atoi(os.Getenv("E2E_SOAK_MEM_MB")); e == nil && v > 0 {
		memBound = int64(v) << 20
	}
	acct, music1 := h.Listener(t, "s24", "music-main", "books-main", "podcasts", "lab-long", "mixed")
	devs := []*harness.Device{music1}
	for len(devs) < 7 {
		devs = append(devs, h.Enroll(t, acct, harness.Unique("s24-d")))
	}
	tracks := pages(t, music1.Client, "/v1/music/tracks?library=music-main", "tracks")
	var flacs []harness.M
	for _, tr := range pages(t, music1.Client, "/v1/music/tracks?library=lab-long", "tracks") {
		if tr.S("title") != "Long Tone 4" {
			flacs = append(flacs, tr)
		}
	}
	books := mediaLegacyPages(t, music1.Client, "/v1/books", "", "books")
	var episodes []harness.M
	for _, s := range music1.Get(t, "/v1/shows").Want(200).M().Ms("shows") {
		for _, e := range mediaLegacyPages(t, music1.Client, "/v1/shows/"+s.S("id")+"/episodes", "", "episodes") {
			if e.S("availability") == "available" {
				episodes = append(episodes, e)
			}
		}
	}
	if len(tracks) == 0 || len(books) == 0 || len(flacs) == 0 {
		t.Fatalf("soak needs tracks (%d), books (%d) and lab-long tones (%d)", len(tracks), len(books), len(flacs))
	}
	if len(episodes) == 0 {
		h.Logf("no available episode: podcast clients only browse")
	}
	m0 := h.Op.Get(t, "/v1/admin/metrics").Want(200).M()
	stats := &s24Stats{byStatus: map[int]int{}}
	// Every soak request is quiet (not in the transcript) but still checked
	// against the contract.
	q := harness.Quiet()
	rng := func(n int) int { return rand.IntN(n) }
	rangeOf := func() harness.Opt {
		start := rng(16384)
		return harness.Range(fmt.Sprintf("bytes=%d-%d", start, start+16383))
	}

	workers := []func(d *harness.Device, i int){
		func(d *harness.Device, i int) { // music browse, search, stream
			switch i % 4 {
			case 0:
				stats.note(d.Get(t, "/v1/albums?limit=50", q))
			case 1:
				stats.note(d.Get(t, "/v1/search?q="+url.QueryEscape([]string{"tone", "synthetic", "long", "duet"}[rng(4)]), q))
			default:
				tr := tracks[rng(len(tracks))]
				stats.note(d.Get(t, "/v1/music/tracks/"+tr.S("id")+"/audio", rangeOf(), q))
			}
		},
		func(d *harness.Device, i int) { // playlists with revisions
			name := harness.Unique("s24")
			p := d.Post(t, "/v1/me/playlists", map[string]any{"name": name, "track_ids": []string{tracks[rng(len(tracks))].S("id")}}, q)
			stats.note(p)
			if p.Status == 201 {
				pm := p.M()
				a := d.Post(t, "/v1/me/playlists/"+pm.S("id")+"/items", map[string]any{"track_ids": []string{tracks[rng(len(tracks))].S("id")}}, harness.IfMatch(pm.S("revision")), harness.Idem(harness.UUID()), q)
				stats.note(a)
				if a.Status == 200 {
					stats.note(d.Delete(t, "/v1/me/playlists/"+pm.S("id"), harness.IfMatch(a.M().S("revision")), q))
				}
			}
		},
		func(d *harness.Device, i int) { // audiobook progress and stream
			b := books[rng(len(books))]
			detail := d.Get(t, "/v1/books/"+b.S("id"), q)
			stats.note(detail)
			if detail.Status != 200 {
				return
			}
			tr := detail.M().Ms("tracks")[0]
			path := "/v1/me/progress/" + b.S("id")
			cur := d.Get(t, path, q)
			if cur.Status != 404 {
				stats.note(cur)
			}
			body := map[string]any{"track_id": tr.S("id"), "position_ms": rng(int(tr.N("duration_ms"))), "media_revision": tr.S("media_revision"), "completed": false}
			var w *harness.Resp
			if cur.Status == 200 {
				w = d.Put(t, path, body, harness.IfMatch(cur.ETag()), q)
			} else {
				w = d.Put(t, path, body, harness.IfNoneMatch("*"), q)
			}
			if w.Status != 412 { // another soak device may have won the race
				stats.note(w)
			}
			stats.note(d.Get(t, "/v1/tracks/"+tr.S("id")+"/audio", harness.Range("bytes=0-32767"), q))
		},
		func(d *harness.Device, i int) { // podcasts
			stats.note(d.Get(t, "/v1/shows", q))
			if len(episodes) > 0 {
				e := episodes[rng(len(episodes))]
				stats.note(d.Get(t, "/v1/episodes/"+e.S("id")+"/audio", harness.Range("bytes=0-16383"), q))
				stats.note(d.Patch(t, "/v1/me/episodes/"+e.S("id"), map[string]any{"read": i%2 == 0}, q))
				stats.note(d.Get(t, "/v1/me/queue", q))
			}
		},
		func(d *harness.Device, i int) { // live transcodes at random offsets
			tr := flacs[rng(len(flacs))]
			r := d.Get(t, fmt.Sprintf("/v1/music/tracks/%s/audio?profile=%s&t=%d", tr.S("id"), []string{"96", "160", "320"}[rng(3)], 1+rng(300)), harness.MaxBody(64<<10), q)
			if r.Status == 429 && r.Code() == "transcode_limit" {
				stats.ops.Add(1) // documented back-pressure, not an error
				return
			}
			stats.note(r)
		},
		func(d *harness.Device, i int) { // sync and home
			stats.note(d.Get(t, []string{"/v1/me/home", "/v1/me/continue", "/v1/sync?limit=100", "/v1/me"}[i%4], q))
		},
		func(d *harness.Device, i int) { // genres, artists, mixed library
			stats.note(d.Get(t, []string{"/v1/genres", "/v1/artists?limit=50", "/v1/books?library=mixed", "/v1/libraries"}[i%4], q))
		},
	}

	h.Step(fmt.Sprintf("soak for %s: %d clients, rescan and podcast run in the middle", dur, len(workers)))
	var stop atomic.Bool
	var wg sync.WaitGroup
	for k, w := range workers {
		wg.Add(1)
		go func(d *harness.Device, w func(*harness.Device, int)) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				w(d, i)
				time.Sleep(time.Duration(700+rng(300)) * time.Millisecond) // <= 4 requests an iteration: under 350/min/device
			}
		}(devs[k], w)
	}
	start := time.Now()
	var samples []s24Sample
	sample := func() {
		fds, thr := h.ProcStat("api")
		s := s24Sample{at: time.Since(start).Round(time.Second), mem: h.MemoryBytes("api"), fds: fds, thr: thr, ffmpeg: h.Processes("api", "ffmpeg")}
		samples = append(samples, s)
		h.Logf("t=%s mem=%d MiB fds=%d threads=%d ffmpeg=%d ops=%d", s.at, s.mem>>20, s.fds, s.thr, s.ffmpeg, stats.ops.Load())
	}
	every := dur / 6
	if every < 10*time.Second {
		every = 10 * time.Second
	}
	midDone := false
	for time.Since(start) < dur {
		sample()
		if !midDone && time.Since(start) >= dur/3 {
			midDone = true
			h.Scan()
			if len(episodes) > 0 {
				base := "https://" + harness.FeedHost + ":8443/systest-base"
				res := h.Collect(harness.Registry{
					Origins: []map[string]any{h.StrictOrigin("feedhost-base", 8443, "/systest-base/")},
					Sources: []map[string]any{{"id": "systest-base", "feed": base + "/feed.xml", "feed_origin": "feedhost-base", "media_origins": []string{"feedhost-base"}}},
				})
				if res.ExitCode != 0 {
					t.Errorf("podcast collector run during the soak exited %d:\n%s", res.ExitCode, harness.Tail(res.Output, 10))
				}
			}
		}
		left := dur - time.Since(start)
		if left > every {
			left = every
		}
		if left > 0 {
			time.Sleep(left)
		}
	}
	stop.Store(true)
	wg.Wait()
	h.Logf("soak: %d operations, statuses %v", stats.ops.Load(), stats.byStatus)

	h.Step("results: no 5xx, no transport errors, no panics, no resource growth")
	if len(stats.bad) > 0 {
		t.Errorf("errors during the soak: %v", stats.bad)
	}
	m1 := h.Op.Get(t, "/v1/admin/metrics").Want(200).M()
	five := func(m harness.M) float64 {
		var n float64
		for _, r := range m.O("routes") {
			if rm, ok := r.(map[string]any); ok {
				n += harness.M(rm).N("status.5xx")
			}
		}
		return n
	}
	if d := five(m1) - five(m0); d != 0 {
		t.Errorf("server counted %v 5xx responses during the soak", d)
	}
	if m1.N("counters.handler_panics") != m0.N("counters.handler_panics") {
		t.Errorf("handler_panics %v -> %v", m0.N("counters.handler_panics"), m1.N("counters.handler_panics"))
	}
	harness.Eventually(t, 2*time.Minute, "ffmpeg processes finish after the soak", func() bool { return h.Processes("api", "ffmpeg") == 0 })
	time.Sleep(3 * time.Second)
	sample()
	first, end := samples[0], samples[len(samples)-1]
	if first.fds > 0 && end.fds > first.fds+16 {
		t.Errorf("open descriptors grew %d -> %d", first.fds, end.fds)
	}
	if first.thr > 0 && end.thr > first.thr+8 {
		t.Errorf("OS threads grew %d -> %d", first.thr, end.thr)
	}
	for _, s := range samples {
		if s.mem > memBound {
			t.Errorf("API memory %d MiB at %s exceeds the %d MiB bound", s.mem>>20, s.at, memBound>>20)
			break
		}
	}
	if st := h.Op.Get(t, "/v1/admin/status").Want(200).M(); st.N("active_streams") != 0 {
		t.Errorf("active_streams %v after the soak", st.N("active_streams"))
	}
	var b []byte
	for _, s := range samples {
		b = append(b, fmt.Sprintf("%s\t%d\t%d\t%d\t%d\n", s.at, s.mem, s.fds, s.thr, s.ffmpeg)...)
	}
	h.WriteArtifact("resources.tsv", b)
}
