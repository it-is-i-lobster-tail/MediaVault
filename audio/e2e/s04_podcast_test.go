//go:build neptone_system

package e2e

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(4, "podcast", parallel, s04Podcast) }

// s04Show is the source this scenario drives (configured in
// e2e/config/overlay.json as online source systest-show, library podcasts).
const s04Source = "systest-show"

// s04Import waits for the API's catalog import (a 1-minute ticker in
// cmd/neptone-api) to commit the batch the collector just staged.
const s04Import = 150 * time.Second

func s04Podcast(h *harness.H) {
	t := h.T
	tag := harness.Unique("s04")
	base := "https://" + harness.FeedHost + ":8443/" + s04Source + "/" + tag
	now := time.Now().UTC().Truncate(time.Second)
	ep := func(n int, file string, published time.Time) harness.FeedItem {
		return harness.FeedItem{GUID: tag + "-ep" + fmt.Sprint(n), Title: fmt.Sprintf("%s episode %d", tag, n), Notes: "Synthetic episode " + fmt.Sprint(n) + " https://example.invalid/notes",
			Published: published, Enclosure: base + "/" + file, Duration: "3"}
	}
	ep1 := ep(1, "ep1.mp3", now.Add(-72*time.Hour))
	ep2 := ep(2, "ep2.mp3", now.Add(-48*time.Hour))
	ep3 := ep(3, "ep3.mp3", now.Add(-24*time.Hour))
	routes := map[string]harness.FeedRoute{}
	for _, f := range []string{"ep1", "ep2", "ep2b", "ep3", "ep4"} {
		h.PutFeedFile(s04Source+"/"+tag+"/"+f+".mp3", h.FixtureMP3(tag+"-"+f))
		routes["/"+s04Source+"/"+tag+"/"+f+".mp3"] = harness.FeedRoute{File: s04Source + "/" + tag + "/" + f + ".mp3", Type: "audio/mpeg"}
	}
	h.SetFeedRoutes(routes)
	version := 0
	writeFeed := func(items ...harness.FeedItem) {
		// A new file per version, then point the route at it (files are never
		// rewritten in place; see harness.SetFeedRoutes).
		version++
		f := fmt.Sprintf("%s/%s/feed-v%d.xml", s04Source, tag, version)
		h.PutFeedFile(f, harness.RSS("System Test Show", "Neptone System Tests", items))
		h.SetFeedRoutes(map[string]harness.FeedRoute{"/" + s04Source + "/" + tag + "/feed.xml": {File: f, Type: "application/rss+xml"}})
	}
	reg := harness.Registry{
		Origins: []map[string]any{h.StrictOrigin("feedhost-show", 8443, "/"+s04Source+"/")},
		Sources: []map[string]any{{"id": s04Source, "feed": base + "/feed.xml", "feed_origin": "feedhost-show", "media_origins": []string{"feedhost-show"}}},
	}

	acct, dev := h.Listener(t, "s04", "podcasts")
	_, outsider := h.Listener(t, "s04-out", "books-main")
	_ = acct

	h.Step("the API has issued an audio reservation for the source")
	var r1 string
	harness.Eventually(t, s04Import, "reservation for "+s04Source, func() bool {
		r := h.Reservation(s04Source)
		r1 = r.S("id")
		return r1 != "" && r.N("bytes") > 0
	})

	h.Step("run 1: collect three episodes over strict mTLS, inspect, import")
	writeFeed(ep1, ep2, ep3)
	since := time.Now()
	res := h.Collect(reg)
	if res.ExitCode != 0 {
		t.Fatalf("collector run 1 failed:\n%s", res.Output)
	}
	reqs := h.FeedRequests(since, "/"+s04Source+"/"+tag+"/")
	var paths []string
	for _, rq := range reqs {
		paths = append(paths, strings.TrimPrefix(rq.Path, "/"+s04Source+"/"+tag+"/"))
		if rq.Listener != "strict" || rq.Client != "urn:neptone:collector:systest" {
			t.Errorf("publisher request not over strict mTLS with the collector identity: %+v", rq)
		}
		for _, hd := range []string{"cookie", "authorization", "referer", "proxy-authorization"} {
			if rq.Headers[hd] != "" {
				t.Errorf("collector sent %s to the publisher: %+v", hd, rq)
			}
		}
	}
	// At most two audio objects per source per sweep, newest first.
	if !slices.Equal(paths, []string{"feed.xml", "ep3.mp3", "ep2.mp3"}) {
		t.Errorf("run 1 publisher requests %v, want feed, ep3, ep2", paths)
	}
	for _, f := range res.Fetches(s04Source) {
		if f.S("tls_version") != "TLS 1.3" || f.S("tls_group") != "X25519MLKEM768" || f.N("status") != 200 {
			t.Errorf("run report record %v", f)
		}
		for k := range f {
			if k == "url" || k == "path" {
				t.Errorf("run report records a %s: %v", k, f)
			}
		}
	}

	h.Step("the show and its episodes appear after the API import")
	var show harness.M
	harness.Eventually(t, s04Import, "show import with two available episodes", func() bool {
		show = s04FindShow(t, dev)
		if show == nil {
			return false
		}
		eps := s04Episodes(t, dev, show.S("id"), tag)
		return eps[ep3.Title].S("availability") == "available" && eps[ep2.Title].S("availability") == "available"
	})
	showID := show.S("id")
	if show.S("library_id") != "podcasts" || show.S("publisher") != "Neptone System Tests" || show.B("followed") || show.N("refreshed_unix") < float64(since.Unix()-5) {
		t.Errorf("show %v", show)
	}
	eps := s04Episodes(t, dev, showID, tag)
	e1, e2, e3 := eps[ep1.Title], eps[ep2.Title], eps[ep3.Title]
	if e1 == nil || e2 == nil || e3 == nil {
		t.Fatalf("episodes of this run: %v", keys(eps))
	}
	if e1.S("availability") != "pending" || e1.S("recovery_action") != "retry_after_collection" || e1.Has("edition_id") {
		t.Errorf("episode 1 (not yet fetched) %v", e1)
	}
	if e3.N("duration_ms") != 3000 || e3.S("edition_id") == "" || e3.Has("recovery_action") || e3.S("published_at") != ep3.Published.Format(time.RFC3339) {
		t.Errorf("episode 3 %v", e3)
	}
	if strings.Contains(e3.S("notes"), "https://") {
		t.Errorf("episode notes keep a URL: %q", e3.S("notes"))
	}
	got := dev.Get(t, "/v1/episodes/"+e3.S("id")).Want(200).M()
	if got.S("id") != e3.S("id") || got.S("show_id") != showID {
		t.Errorf("GET episode %v", got)
	}

	h.Step("an account without the podcasts grant sees nothing of it")
	outsider.Get(t, "/v1/shows/"+showID).Want(404)
	outsider.Get(t, "/v1/episodes/"+e3.S("id")).Want(404)
	outsider.Get(t, "/v1/episodes/"+e3.S("id")+"/audio").Want(404)
	if s04FindShow(t, outsider) != nil {
		t.Errorf("show listed for an account without the podcasts grant")
	}

	h.Step("ranged playback of an available episode")
	a := dev.Get(t, "/v1/episodes/"+e3.S("id")+"/audio", harness.Range("bytes=0-99")).Want(206)
	if len(a.Body) != 100 || a.Header.Get("X-Neptone-Edition") != e3.S("edition_id") {
		t.Errorf("episode audio: %d bytes, edition %q", len(a.Body), a.Header.Get("X-Neptone-Edition"))
	}
	dev.Get(t, "/v1/episodes/"+e1.S("id")+"/audio").WantProblem(409, "episode_audio_unavailable")

	h.Step("follow; earlier episodes are catch-up, not inbox")
	dev.Put(t, "/v1/me/follows/"+showID, nil).Want(204)
	dev.Put(t, "/v1/me/follows/"+showID, nil).Want(204)
	show = dev.Get(t, "/v1/shows/"+showID).Want(200).M()
	if !show.B("followed") {
		t.Errorf("show not followed: %v", show)
	}
	var catchUp []string
	for _, c := range show.Ms("catch_up") {
		catchUp = append(catchUp, c.S("title"))
	}
	if !slices.Contains(catchUp, ep3.Title) || !slices.Contains(catchUp, ep2.Title) || slices.Contains(catchUp, ep1.Title) {
		t.Errorf("catch_up %v: want the available episodes 2 and 3", catchUp)
	}
	if n := s04InboxTitles(t, dev, "new", tag); len(n) != 0 {
		t.Errorf("inbox before any new episode: %v", n)
	}
	if !s04Episodes(t, dev, showID, tag)[ep3.Title].B("previously_published") {
		t.Errorf("episode published before the follow is not previously_published")
	}

	h.Step("episode state: read, pin, completed")
	dev.Patch(t, "/v1/me/episodes/"+e3.S("id"), map[string]any{"read": true}).Want(204)
	dev.Patch(t, "/v1/me/episodes/"+e1.S("id"), map[string]any{"pin": true}).Want(204)
	dev.Patch(t, "/v1/me/episodes/"+e1.S("id"), map[string]any{}, harness.Invalid()).Want(400)
	dev.Patch(t, "/v1/me/episodes/"+e3.S("id"), map[string]any{"completed": true}).Want(204)
	st := dev.Get(t, "/v1/episodes/"+e3.S("id")).Want(200).M()
	if !st.B("read") || !st.B("completed") || st.B("pin") {
		t.Errorf("episode 3 state %v", st)
	}
	if !dev.Get(t, "/v1/episodes/"+e1.S("id")).Want(200).M().B("pin") {
		t.Errorf("episode 1 not pinned")
	}
	if p := s04InboxTitles(t, dev, "played", tag); !slices.Contains(p, ep3.Title) {
		t.Errorf("played inbox %v lacks episode 3", p)
	}

	h.Step("queue: create, revision conflict, next playable skips pending")
	q := dev.Put(t, "/v1/me/queue", map[string]any{"episode_ids": []string{e1.S("id"), e2.S("id")}}, harness.IfNoneMatch("*")).Want(200)
	qrev := q.ETag()
	if q.M().S("next_playable_id") != e2.S("id") {
		t.Errorf("next_playable_id %q, want episode 2 (episode 1 is pending)", q.M().S("next_playable_id"))
	}
	dev.Put(t, "/v1/me/queue", map[string]any{"episode_ids": []string{e2.S("id")}}, harness.IfNoneMatch("*")).Want(412)
	q = dev.Put(t, "/v1/me/queue", map[string]any{"episode_ids": []string{e2.S("id"), e1.S("id")}}, harness.IfMatch(qrev)).Want(200)
	dev.Put(t, "/v1/me/queue", map[string]any{"episode_ids": []string{e1.S("id")}}, harness.IfMatch(qrev)).Want(412)
	if g := dev.Get(t, "/v1/me/queue").Want(200); !slices.Equal(strs(g.M().L("episode_ids")), []string{e2.S("id"), e1.S("id")}) || g.ETag() != q.ETag() {
		t.Errorf("queue read back %v etag %q", g.M(), g.ETag())
	}
	if !dev.Get(t, "/v1/episodes/"+e2.S("id")).Want(200).M().B("queued") {
		t.Errorf("episode 2 not marked queued")
	}

	h.Step("progress on episode 2 against its current edition")
	oldEdition := e2.S("edition_id")
	pr := dev.Put(t, "/v1/me/episodes/"+e2.S("id")+"/progress", map[string]any{"edition_id": oldEdition, "position_ms": 1500, "completed": false}, harness.IfNoneMatch("*")).Want(200)
	prRev := pr.ETag()

	h.Step("run 2: a new episode, a replaced enclosure, a removed item")
	harness.Eventually(t, s04Import, "a fresh reservation after run 1 was consumed", func() bool {
		r := h.Reservation(s04Source)
		return r.S("id") != "" && r.S("id") != r1
	})
	ep2b := ep2
	ep2b.Enclosure = base + "/ep2b.mp3"
	ep4 := ep(4, "ep4.mp3", time.Now().UTC().Add(time.Minute))
	writeFeed(ep1, ep2b, ep4)
	since = time.Now()
	res = h.Collect(reg)
	if res.ExitCode != 0 {
		t.Fatalf("collector run 2 failed:\n%s", res.Output)
	}
	paths = nil
	for _, rq := range h.FeedRequests(since, "/"+s04Source+"/"+tag+"/") {
		paths = append(paths, strings.TrimPrefix(rq.Path, "/"+s04Source+"/"+tag+"/"))
	}
	if !slices.Equal(paths, []string{"feed.xml", "ep4.mp3", "ep2b.mp3"}) {
		t.Errorf("run 2 publisher requests %v, want feed, ep4, ep2b", paths)
	}

	var e4 harness.M
	harness.Eventually(t, s04Import, "run 2 import (episode 4 available)", func() bool {
		e4 = s04Episodes(t, dev, showID, tag)[ep4.Title]
		return e4 != nil && e4.S("availability") == "available"
	})

	h.Step("the new episode reaches the inbox of the follower")
	if n := s04InboxTitles(t, dev, "new", tag); !slices.Equal(n, []string{ep4.Title}) {
		t.Errorf("inbox new %v, want only episode 4", n)
	}
	if e4.B("previously_published") {
		t.Errorf("episode 4 marked previously_published")
	}

	h.Step("the replaced enclosure is a candidate edition until the operator approves it")
	eds := h.Op.Get(t, "/v1/admin/episodes/"+e2.S("id")+"/editions").Want(200).M().Ms("editions")
	var newEdition string
	for _, ed := range eds {
		switch {
		case ed.S("edition_id") == oldEdition:
			if !ed.B("current") || !ed.B("available") {
				t.Errorf("old edition %v", ed)
			}
		case ed.B("available") && !ed.B("current"):
			newEdition = ed.S("edition_id")
		}
	}
	if len(eds) != 2 || newEdition == "" {
		t.Fatalf("episode 2 editions %v: want the current one and an available candidate", eds)
	}
	if cur := dev.Get(t, "/v1/episodes/"+e2.S("id")).Want(200).M().S("edition_id"); cur != oldEdition {
		t.Errorf("edition switched without approval: %q", cur)
	}
	dev.Get(t, "/v1/episodes/"+e2.S("id")+"/audio?edition="+oldEdition, harness.Range("bytes=0-9")).Want(206)
	dev.Post(t, "/v1/admin/episodes/"+e2.S("id")+"/edition", map[string]any{"edition_id": newEdition}).WantProblem(403, "operator_required")
	h.Op.Post(t, "/v1/admin/episodes/"+e2.S("id")+"/edition", map[string]any{"edition_id": "00000000000000000000000000000000"}).Want(404, 409)
	rcpt := h.Op.Post(t, "/v1/admin/episodes/"+e2.S("id")+"/edition", map[string]any{"edition_id": newEdition}).Want(200).M()
	if rcpt.S("audit_id") == "" {
		t.Errorf("approval receipt %v", rcpt)
	}

	h.Step("after approval the old edition needs confirmation; saved progress is unchanged")
	dev.Get(t, "/v1/episodes/"+e2.S("id")+"/audio?edition="+url.QueryEscape(oldEdition)).WantProblem(409, "edition_confirmation_required")
	if a := dev.Get(t, "/v1/episodes/"+e2.S("id")+"/audio", harness.Range("bytes=0-9")).Want(206); a.Header.Get("X-Neptone-Edition") != newEdition {
		t.Errorf("served edition %q, want %q", a.Header.Get("X-Neptone-Edition"), newEdition)
	}
	p := dev.Get(t, "/v1/me/episodes/"+e2.S("id")+"/progress").Want(200)
	if p.M().S("edition_id") != oldEdition || p.M().N("position_ms") != 1500 || p.ETag() != prRev {
		t.Errorf("progress after approval %v (etag %q)", p.M(), p.ETag())
	}
	dev.Put(t, "/v1/me/episodes/"+e2.S("id")+"/progress", map[string]any{"edition_id": newEdition, "position_ms": 0, "completed": false}, harness.IfMatch(prRev)).WantProblem(409, "edition_confirmation_required")
	dev.Put(t, "/v1/me/episodes/"+e2.S("id")+"/progress", map[string]any{"edition_id": oldEdition, "position_ms": 10, "completed": false}, harness.IfMatch(prRev)).WantProblem(409, "episode_edition_unavailable")
	dev.Put(t, "/v1/me/episodes/"+e2.S("id")+"/progress", map[string]any{"edition_id": newEdition, "position_ms": 0, "completed": false, "accept_edition_change": true}, harness.IfMatch(prRev)).Want(200)

	h.Step("an item removed from the feed keeps its accepted audio")
	e3 = s04Episodes(t, dev, showID, tag)[ep3.Title]
	if e3 == nil || e3.S("availability") != "available" {
		t.Errorf("removed feed item: %v", e3)
	} else {
		dev.Get(t, "/v1/episodes/"+e3.S("id")+"/audio", harness.Range("bytes=0-9")).Want(206)
	}

	h.Step("operator diagnostics: runs and redacted source status")
	runs := h.Op.Get(t, "/v1/admin/podcast-runs").Want(200).M().Ms("runs")
	n := 0
	for _, r := range runs {
		if r.S("source_id") == s04Source && r.N("committed_unix") >= float64(since.Unix()-5) {
			n++
		}
	}
	if n == 0 {
		t.Errorf("no committed run for %s since run 2 in %v", s04Source, runs)
	}
	srcs := h.Op.Get(t, "/v1/admin/podcast-sources").Want(200)
	if strings.Contains(string(srcs.Body), harness.FeedHost) || strings.Contains(string(srcs.Body), "https://") {
		t.Errorf("podcast source status leaks the feed URL: %s", srcs.Body)
	}
	for _, s := range srcs.M().Ms("sources") {
		if s.S("source_id") == s04Source && (!s.B("online") || s.N("generation") < 2 || s.S("library_id") != "podcasts") {
			t.Errorf("source status %v", s)
		}
	}

	h.Step("unfollow keeps progress and pins")
	dev.Delete(t, "/v1/me/follows/"+showID).Want(204)
	if dev.Get(t, "/v1/shows/"+showID).Want(200).M().B("followed") {
		t.Errorf("still followed after unfollow")
	}
	if !dev.Get(t, "/v1/episodes/"+e1.S("id")).Want(200).M().B("pin") {
		t.Errorf("pin lost on unfollow")
	}
	dev.Get(t, "/v1/me/episodes/"+e2.S("id")+"/progress").Want(200)
}

func s04FindShow(t testing.TB, c *harness.Device) harness.M {
	for _, s := range pages(t, c.Client, "/v1/shows?q="+url.QueryEscape("System Test Show"), "shows") {
		if s.S("title") == "System Test Show" {
			return s
		}
	}
	return nil
}

// s04Episodes maps this run's episode titles to episodes.
func s04Episodes(t testing.TB, c *harness.Device, show, tag string) map[string]harness.M {
	out := map[string]harness.M{}
	for _, e := range pages(t, c.Client, "/v1/shows/"+show+"/episodes", "episodes") {
		if strings.HasPrefix(e.S("title"), tag+" ") {
			out[e.S("title")] = e
		}
	}
	return out
}

func s04InboxTitles(t testing.TB, c *harness.Device, state, tag string) []string {
	var out []string
	for _, e := range pages(t, c.Client, "/v1/me/inbox?state="+state, "episodes") {
		if strings.HasPrefix(e.S("title"), tag+" ") {
			out = append(out, e.S("title"))
		}
	}
	return out
}
