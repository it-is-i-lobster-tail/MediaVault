package podcast

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	podfeed "github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

type syncChange struct {
	Op     string                     `json:"op"`
	Kind   string                     `json:"kind"`
	ID     string                     `json:"id"`
	Reason string                     `json:"reason"`
	Item   map[string]json.RawMessage `json:"item"`
}

type pods struct {
	t    *testing.T
	x    *audiocoretest.Fixture
	m    *Module
	h    http.Handler
	a, b *audiocoretest.Caller
	root *os.Root
	// show is the show title batches carry; "Fixture Show" when empty.
	show string
}

func newPods(t *testing.T) *pods {
	s := &pods{t: t}
	s.x = audiocoretest.New(t, func() []audiocore.Module { s.m = New(); return []audiocore.Module{s.m} })
	s.x.App.Close()
	c := &s.x.Config
	c.Podcasts = &PodcastConfig{Staging: filepath.Join(c.StateDir, "../pod-input"), Reports: filepath.Join(c.StateDir, "../pod-reports"), Store: filepath.Join(c.StateDir, "../pod-store"),
		Sources: []PodcastSource{{ID: "source", Library: "demo", Title: "Fixture"}}, MaxBytes: 512 << 20}
	for _, p := range []string{c.Podcasts.Staging, c.Podcasts.Reports, c.Podcasts.Store} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	if ff, e := exec.LookPath("ffmpeg"); e == nil {
		c.FFmpeg = ff
	}
	s.x.App = s.x.Open(t)
	s.h = s.x.Handler()
	var e error
	if s.root, e = os.OpenRoot(c.Podcasts.Staging); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.root.Close() })
	s.a, _ = s.x.Enroll(t, s.h, "alice", "alice")
	s.b, _ = s.x.Enroll(t, s.h, "bob", "bob")
	s.grant("alice", "demo")
	s.grant("bob", "demo")
	return s
}

func (s *pods) grant(account string, libs ...string) {
	s.x.Share(s.t, account, libs...)
}

// image stages a small PNG (made by ffmpeg) or arbitrary bytes into the batch.
func (s *pods) image(batch, name string, raw []byte) *podfeed.Artwork {
	s.t.Helper()
	p := filepath.Join(s.x.Config.Podcasts.Staging, batch, name)
	if raw == nil {
		if out, e := exec.Command(s.x.Config.FFmpeg, "-v", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c="+name+":s=64x64:d=1", "-frames:v", "1", "-f", "image2", "-c:v", "png", p).CombinedOutput(); e != nil {
			s.t.Fatalf("%v %s", e, out)
		}
		raw, _ = os.ReadFile(p)
	} else if e := os.WriteFile(p, raw, 0600); e != nil {
		s.t.Fatal(e)
	}
	sum := sha256.Sum256(raw)
	return &podfeed.Artwork{File: batch + "/" + name, Digest: hex.EncodeToString(sum[:]), Bytes: int64(len(raw)), Type: http.DetectContentType(raw)}
}

// batch imports episodes keyed by title, each with its own audio.
func (s *pods) batch(name string, gen int64, titles []string, art *podfeed.Artwork, epArt map[string]*podfeed.Artwork) {
	s.t.Helper()
	dir := filepath.Join(s.x.Config.Podcasts.Staging, name)
	_ = os.Mkdir(dir, 0700)
	title := s.show
	if title == "" {
		title = "Fixture Show"
	}
	b := podfeed.Batch{Version: 1, ID: name, Source: "source", Generation: gen, Title: title, Publisher: "Publisher", Artwork: art}
	for _, title := range titles {
		data := "audio of " + title
		file := strings.ReplaceAll(title, " ", "-") + ".mp3"
		if e := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); e != nil {
			s.t.Fatal(e)
		}
		b.Episodes = append(b.Episodes, podfeed.Episode{Key: title, Title: title, InFeed: true, Status: "available", Codec: "mp3", Bytes: int64(len(data)), File: name + "/" + file,
			DurationMS: 60000, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(data))), Published: "2026-01-02T03:04:05Z", Artwork: epArt[title]})
	}
	if e := s.m.importPodcastBatch(s.t.Context(), s.root, b); e != nil {
		s.t.Fatalf("import %s: %v", name, e)
	}
}

func (s *pods) do(cert *audiocoretest.Caller, method, path, body string, hdr map[string]string, want int) []byte {
	s.t.Helper()
	w := audiocoretest.Serve(s.h, audiocoretest.Request(cert, method, path, body, hdr))
	if w.Code != want {
		s.t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.Bytes()
}

func (s *pods) sync(cert *audiocoretest.Caller, cursor string, limit int) (map[string]syncChange, string) {
	s.t.Helper()
	out := map[string]syncChange{}
	for range 1000 {
		target := fmt.Sprintf("/v1/sync?limit=%d", limit)
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		var p struct {
			Changes []syncChange `json:"changes"`
			Next    string       `json:"next_cursor"`
			More    bool         `json:"has_more"`
		}
		if e := json.Unmarshal(s.do(cert, "GET", target, "", nil, 200), &p); e != nil {
			s.t.Fatal(e)
		}
		for _, c := range p.Changes {
			if c.Kind != "library" {
				out[c.Kind+"/"+c.ID] = c
			}
		}
		cursor = p.Next
		if !p.More {
			return out, cursor
		}
	}
	s.t.Fatal("sync did not finish")
	return nil, ""
}

func (s *pods) episode(title string) (id, edition string) {
	s.t.Helper()
	if e := s.x.App.Read().QueryRow("SELECT id,current_edition FROM podcast_episodes WHERE title=?", title).Scan(&id, &edition); e != nil {
		s.t.Fatal(e)
	}
	return
}

func member(c syncChange, kind string) map[string]any {
	var v map[string]any
	_ = json.Unmarshal(c.Item[kind], &v)
	return v
}

func TestPodcastSyncStateSearchHomeArtwork(t *testing.T) {
	s := newPods(t)
	if s.x.Config.FFmpeg == "" {
		t.Skip("ffmpeg unavailable")
	}
	_ = os.Mkdir(filepath.Join(s.x.Config.Podcasts.Staging, "b1"), 0700)
	cover, own := s.image("b1", "red", nil), s.image("b1", "blue", nil)
	hostile := s.image("b1", "bad.png", append([]byte("\x89PNG\r\n\x1a\n"), []byte(strings.Repeat("<script>", 64))...))
	s.batch("b1", 1, []string{"Pilot Episode", "Second Talk", "Third Talk"}, cover, map[string]*podfeed.Artwork{"Pilot Episode": own, "Third Talk": hostile})
	pilot, pilotEdition := s.episode("Pilot Episode")
	second, _ := s.episode("Second Talk")
	third, _ := s.episode("Third Talk")
	var show string
	_ = s.x.App.Read().QueryRow("SELECT id FROM podcast_shows").Scan(&show)

	snap, cur := s.sync(s.a, "", 2)
	if c := snap["show/"+show]; c.Op != "upsert" || c.Reason != "access_granted" || member(c, "show")["artwork_hash"] != cover.Digest {
		t.Fatalf("show snapshot: %+v", snap)
	}
	if member(snap["episode/"+pilot], "episode")["artwork_hash"] != own.Digest || member(snap["episode/"+second], "episode")["artwork_hash"] != cover.Digest {
		t.Fatalf("episode artwork: %s %s", snap["episode/"+pilot].Item["episode"], snap["episode/"+second].Item["episode"])
	}
	if member(snap["episode/"+third], "episode")["artwork_hash"] != cover.Digest {
		t.Fatalf("hostile episode image accepted: %s", snap["episode/"+third].Item["episode"])
	}
	_, bobCur := s.sync(s.b, "", 100)

	// Artwork is served to granted accounts only; the hostile image never is.
	s.do(s.a, "GET", "/v1/artwork/"+own.Digest+"?size=96", "", nil, 200)
	s.do(s.a, "GET", "/v1/artwork/"+cover.Digest, "", nil, 200)
	s.do(s.a, "GET", "/v1/artwork/"+hostile.Digest, "", nil, 404)

	// Alice's writes (all idempotent) reach her feed and not bob's.
	key := func(k string) map[string]string { return map[string]string{"Idempotency-Key": k} }
	s.do(s.a, "PUT", "/v1/me/follows/"+show, "", key("f0000000-0000-4000-8000-000000000001"), 204)
	s.do(s.a, "PUT", "/v1/me/follows/"+show, "", key("f0000000-0000-4000-8000-000000000001"), 204)
	s.do(s.a, "PATCH", "/v1/me/episodes/"+second, `{"read":true}`, key("f0000000-0000-4000-8000-000000000002"), 204)
	prog := fmt.Sprintf(`{"edition_id":%q,"position_ms":1500,"completed":false}`, pilotEdition)
	h := key("f0000000-0000-4000-8000-000000000003")
	h["If-None-Match"] = "*"
	first := s.do(s.a, "PUT", "/v1/me/episodes/"+pilot+"/progress", prog, h, 200)
	if again := s.do(s.a, "PUT", "/v1/me/episodes/"+pilot+"/progress", prog, h, 200); string(again) != string(first) {
		t.Fatalf("progress replay differs: %s %s", first, again)
	}
	s.do(s.a, "PUT", "/v1/me/episodes/"+pilot+"/progress", strings.Replace(prog, "1500", "1501", 1), h, 422)
	q := map[string]string{"If-None-Match": "*", "Idempotency-Key": "f0000000-0000-4000-8000-000000000004"}
	s.do(s.a, "PUT", "/v1/me/queue", fmt.Sprintf(`{"episode_ids":[%q,%q]}`, second, pilot), q, 200)
	var mark map[string]any
	_ = json.Unmarshal(s.do(s.a, "POST", "/v1/me/bookmarks", fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"quote"}`, pilot, pilotEdition), nil, 201), &mark)

	delta, cur := s.sync(s.a, cur, 3)
	if !member(delta["show/"+show], "show")["followed"].(bool) {
		t.Fatalf("follow not in feed: %+v", delta)
	}
	if v := member(delta["episode/"+second], "episode"); v["read"] != true || v["queued"] != true || v["previously_published"] != true {
		t.Fatalf("episode state not in feed: %v", v)
	}
	if v := member(delta["episode_progress/"+pilot], "episode_progress"); v["edition_id"] != pilotEdition || v["position_ms"] != 1500.0 {
		t.Fatalf("progress: %v", v)
	}
	if v := member(delta["episode_queue/queue"], "episode_queue"); fmt.Sprint(v["episode_ids"]) != fmt.Sprint([]any{second, pilot}) || v["revision"] == "" {
		t.Fatalf("queue: %v", v)
	}
	if v := member(delta["episode_bookmark/"+mark["id"].(string)], "episode_bookmark"); v["label"] != "quote" {
		t.Fatalf("bookmark: %+v", delta)
	}
	if bob, _ := s.sync(s.b, bobCur, 100); len(bob) != 0 {
		t.Fatalf("bob sees alice's state: %+v", bob)
	}

	// A new episode after the follow: catalog change for both, and alice's
	// recently added; home also resumes the pilot at its edition.
	_ = os.Mkdir(filepath.Join(s.x.Config.Podcasts.Staging, "b2"), 0700)
	s.batch("b2", 2, []string{"Pilot Episode", "Second Talk", "Third Talk", "Fresh News"}, nil, nil)
	fresh, _ := s.episode("Fresh News")
	delta, cur = s.sync(s.a, cur, 50)
	// Only the new episode changed (the show is re-sent only when its
	// refreshed_unix second moved on).
	delete(delta, "show/"+show)
	if len(delta) != 1 || delta["episode/"+fresh].Reason != "changed" {
		t.Fatalf("import delta: %+v", delta)
	}
	if v := member(delta["episode/"+fresh], "episode"); v["artwork_hash"] != cover.Digest {
		t.Fatalf("cover lost on a batch without artwork: %v", v)
	}
	home := string(s.do(s.a, "GET", "/v1/me/home", "", nil, 200))
	if !strings.Contains(home, `"edition_id":"`+pilotEdition+`"`) || !strings.Contains(home, `"recently_added":[{"episode":{"id":"`+fresh) {
		t.Fatalf("home: %s", home)
	}
	if home := string(s.do(s.b, "GET", "/v1/me/home", "", nil, 200)); strings.Contains(home, fresh) {
		t.Fatalf("bob's home shows alice's follow: %s", home)
	}

	// List and admin queries are strict.
	for _, target := range []string{"/v1/me/inbox?state=new&x=1", "/v1/shows?q=a&q=b", "/v1/shows/" + show + "/episodes?state=new"} {
		s.do(s.a, "GET", target, "", nil, 400)
	}
	for _, target := range []string{"/v1/admin/podcast-sources?x=1", "/v1/admin/podcast-runs?limit=1", "/v1/admin/episodes/" + pilot + "/editions?x"} {
		if w := s.x.Req(s.h, "GET", target, "", nil); w.Code != 400 {
			t.Fatalf("%s: %d", target, w.Code)
		}
	}
	// Search: shows and episodes, literal syntax, grant-scoped.
	if e := s.x.App.CatchUpSearch(t.Context()); e != nil {
		t.Fatal(e)
	}
	res := string(s.do(s.a, "GET", "/v1/search?scope=podcasts&q=fresh&kinds=episode", "", nil, 200))
	if !strings.Contains(res, `"kind":"episode"`) || !strings.Contains(res, fresh) {
		t.Fatalf("episode search: %s", res)
	}
	if res := string(s.do(s.a, "GET", "/v1/search?scope=podcasts&q=fixture&kinds=show", "", nil, 200)); !strings.Contains(res, show) {
		t.Fatalf("show search: %s", res)
	}
	for _, q := range []string{`"`, `fresh OR x`, `title:fresh`, `*`, `NEAR(a b)`} {
		s.do(s.a, "GET", "/v1/search?scope=podcasts&q="+url.QueryEscape(q), "", nil, 200)
	}

	// Revocation tombstones everything of the library; the queue is re-sent
	// filtered; a re-grant re-delivers.
	s.grant("alice")
	gone, cur := s.sync(s.a, cur, 2)
	for _, k := range []string{"show/" + show, "episode/" + pilot, "episode_progress/" + pilot, "episode_bookmark/" + mark["id"].(string)} {
		if gone[k].Op != "delete" || gone[k].Reason != "access_revoked" {
			t.Fatalf("revocation of %s: %+v", k, gone[k])
		}
	}
	if v := member(gone["episode_queue/queue"], "episode_queue"); len(v["episode_ids"].([]any)) != 0 {
		t.Fatalf("queue after revoke: %v", v)
	}
	rev := member(gone["episode_queue/queue"], "episode_queue")["revision"]
	headers := map[string]string{"If-Match": fmt.Sprintf("%q", rev)}
	for _, ep := range []string{pilot, audiocore.NewID()} {
		s.do(s.a, "PUT", "/v1/me/queue", fmt.Sprintf(`{"episode_ids":[%q]}`, ep), headers, 404)
	}
	s.do(s.a, "PUT", "/v1/me/queue", `{"episode_ids":[]}`, headers, 200)
	s.do(s.a, "GET", "/v1/artwork/"+own.Digest, "", nil, 404)
	if res := string(s.do(s.a, "GET", "/v1/search?scope=podcasts&q=fresh", "", nil, 200)); strings.Contains(res, fresh) {
		t.Fatalf("revoked search hit: %s", res)
	}
	s.grant("alice", "demo")
	back, _ := s.sync(s.a, cur, 2)
	if back["episode_progress/"+pilot].Reason != "access_granted" || len(member(back["episode_queue/queue"], "episode_queue")["episode_ids"].([]any)) != 2 {
		t.Fatalf("re-grant: %+v", back)
	}

	// The media resolver names the edition, not the digest.
	f, e := s.m.ResolveMedia(t.Context(), audiocoretest.Principal(t, s.x.App, "alice"), audiocore.MediaRef{Kind: audiocore.KindPodcast, ID: pilot})
	if e != nil || f.EditionID != pilotEdition || f.Digest == pilotEdition {
		t.Fatalf("resolved edition %q (digest %q): %v", f.EditionID, f.Digest, e)
	}
}
