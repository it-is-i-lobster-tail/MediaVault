package audioserver

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// podcastApp opens the full composition with podcasts enabled.
func podcastApp(t *testing.T) (*App, *audiocoretest.Fixture) {
	t.Helper()
	f := audiocoretest.New(t, Modules)
	f.App.Close()
	d := t.TempDir()
	audiocoretest.SeedLibrary(t, f.DB, "pods", "podcasts", "")
	f.Config.Podcasts = &PodcastConfig{Staging: d + "/in", Reports: d + "/reports", Store: d + "/store", MaxBytes: 512 << 20, Sources: []PodcastSource{{ID: "source", Library: "pods", Title: "Fixture"}}}
	for _, p := range []string{d + "/in", d + "/reports", d + "/store"} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	a, e := Open(f.Config, f.DB, f.App.Access, audiocoretest.Quiet())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(a.Close)
	return a, f
}

// Bookmark bodies are decoded once, strictly, from the original bytes by the
// provider chosen on the selector members, matching the baseline union decode.
func TestBookmarkBodyDispatch(t *testing.T) {
	a, f := podcastApp(t)
	h := a.Handler(f.Check)
	id := strings.Repeat("a", 32)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"episode_id":0,"edition_id":"` + id + `","label":"a"}`, 400},
		{`{"episode_id":false,"edition_id":"` + id + `","label":"a"}`, 400},
		{`{"edition_id":0,"label":"a"}`, 400},
		{`{"book_id":"` + id + `","track_id":"t","media_revision":"m","label":"a","episode_id":"","edition_id":null}`, 404},
		{`{"episode_id":"` + id + `","edition_id":"` + id + `","label":"a","book_id":"","completed":false}`, 404},
		{`{"episode_id":"` + id + `","edition_id":"` + id + `","label":"a","completed":true}`, 400},
		{`{"episode_id":"` + id + `","edition_id":"` + id + `","label":"a","book_id":"x"}`, 400},
		{`{"book_id":"` + id + `","label":"a","label":"b"}`, 400},
		{`{"book_id":"` + id + `","label":"a","Label":"b"}`, 400},
		{`{"book_id":"` + id + `","label":"a","unknown":""}`, 400},
	} {
		if w := f.Req(h, "POST", "/v1/me/bookmarks", tc.body, nil); w.Code != tc.code {
			t.Errorf("%s: %d %s", tc.body, w.Code, w.Body)
		}
	}
}

func TestAdminScansOrderedByLibrary(t *testing.T) {
	f := audiocoretest.New(t, Modules)
	f.App.Close()
	for _, lib := range []string{"zeta", "alpha", "mid", "beta", "omega"} {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/.mediavault-library", []byte("disk"), 0600); err != nil {
			t.Fatal(err)
		}
		f.Config.MediaRoots[lib] = dir
		audiocoretest.SeedLibrary(t, f.DB, lib, "audiobooks", dir)
	}
	a, e := Open(f.Config, f.DB, f.App.Access, audiocoretest.Quiet())
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	f.App = a.App
	f.Share(t, "admin", "demo", "alpha", "beta", "mid", "omega", "zeta")
	h := a.Handler(f.Check)
	for range 5 {
		w := f.Req(h, "GET", "/v1/admin/scans", "", nil)
		var out struct {
			Scans []struct {
				Library string `json:"library_id"`
			} `json:"scans"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || w.Code != 200 {
			t.Fatal(w.Code, e)
		}
		var ids []string
		for _, s := range out.Scans {
			ids = append(ids, s.Library)
		}
		if strings.Join(ids, ",") != "alpha,beta,demo,mid,omega,zeta" {
			t.Fatalf("order %v", ids)
		}
	}
}
