//go:build neptone_system

package e2e

import (
	"os"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(28, "artwork_grants", serial, s28ArtworkGrants) }

// s28ArtworkGrants: a book's folder cover becomes its artwork_hash after a
// scan, the renditions are served only to accounts granted the book's
// library, and removing the cover clears it. Shows and episodes are checked
// the same way when the catalog has covers for them. Serial: it rescans
// lab-hostile (scenario 16's library) and restores it.
func s28ArtworkGrants(h *harness.H) {
	t := h.T
	dirRel := "lab-hostile/books/Lab Author/Lab Book"
	cover := h.LabPath(dirRel + "/cover.jpg")
	acctA, a := h.Listener(t, "s28a", "lab-hostile", "podcasts")
	_, b := h.Listener(t, "s28b", "books-main")
	_ = acctA
	labBook := func() harness.M {
		t.Helper()
		// The seeded "Lab Author/Lab Book" holds a copy of the synthetic Two
		// Part Book's first track, so its title comes from that file's tags.
		var titles []string
		for _, bk := range mediaLegacyPages(t, a.Client, "/v1/books", "library=lab-hostile", "books") {
			titles = append(titles, bk.S("title"))
			if bk.S("title") == "Lab Book" || bk.S("title") == bookTwoPart {
				return a.Get(t, "/v1/books/"+bk.S("id")).Want(200).M()
			}
		}
		t.Fatalf("lab-hostile has no seeded lab book (titles %v)", titles)
		return nil
	}
	rescan := func() {
		t.Helper()
		roots, out := runIndexer(h)
		r := roots["lab-hostile/audiobook"]
		if r.failed {
			t.Fatalf("lab-hostile audiobook scan failed:\n%s", out)
		}
		h.Restart("api") // imports at start instead of waiting for the minute tick
		waitScanImport(h, t, "lab-hostile", "primary", r.generation)
	}
	defer func() {
		if _, e := os.Stat(cover); e == nil {
			h.RemoveFile(cover)
			rescan()
		}
	}()

	h.Step("the lab book has no cover yet")
	if _, e := os.Stat(cover); e == nil {
		h.RemoveFile(cover)
		rescan()
	}
	book := labBook()
	if !book.IsNull("artwork_hash") {
		t.Fatalf("Lab Book already has artwork %s", book.S("artwork_hash"))
	}

	h.Step("add a folder cover and rescan")
	h.Ffmpeg("-f", "lavfi", "-i", "color=c=0x3366cc:s=400x400", "-frames:v", "1", "/lab/"+dirRel+"/cover.jpg")
	_ = os.Chmod(cover, 0o644)
	rescan()
	book = labBook()
	hash := book.S("artwork_hash")
	if len(hash) != 64 {
		t.Fatalf("Lab Book artwork_hash after adding cover.jpg: %v", book.S("artwork_hash"))
	}
	if hash != h.FileSHA256(cover) {
		t.Errorf("artwork_hash %s is not the SHA-256 of the cover file %s", hash, h.FileSHA256(cover))
	}
	for _, bk := range mediaLegacyPages(t, a.Client, "/v1/books", "library=lab-hostile", "books") {
		if bk.S("id") == book.S("id") && bk.S("artwork_hash") != hash {
			t.Errorf("book list artwork_hash %q differs from the detail %s", bk.S("artwork_hash"), hash)
		}
	}

	h.Step("the cover is served to the granted account only")
	s28CheckArtwork(t, a.Client, b.Client, hash, "book cover")

	h.Step("shows and episodes: covers follow the podcasts grant")
	shows, eps, seen := 0, 0, map[string]bool{}
	for _, s := range mediaLegacyPages(t, a.Client, "/v1/shows", "", "shows") {
		if hs := s.S("artwork_hash"); hs != "" && !seen[hs] {
			seen[hs] = true
			shows++
			s28CheckArtwork(t, a.Client, b.Client, hs, "show "+s.S("title"))
		}
		for _, e := range mediaLegacyPages(t, a.Client, "/v1/shows/"+s.S("id")+"/episodes", "", "episodes") {
			if he := e.S("artwork_hash"); he != "" && !seen[he] {
				seen[he] = true
				eps++
				s28CheckArtwork(t, a.Client, b.Client, he, "episode "+e.S("title"))
			}
		}
	}
	if shows+eps == 0 {
		h.Logf("no show or episode carries artwork: the e2e collector is strict-mode, which never fetches covers (docs/podcast-ingest.md); show/episode grant checks not exercised")
	}

	h.Step("removing the cover clears artwork_hash and stops serving it")
	h.RemoveFile(cover)
	rescan()
	if book = labBook(); !book.IsNull("artwork_hash") {
		t.Errorf("artwork_hash after the cover was removed: %s", book.S("artwork_hash"))
	}
	a.Get(t, "/v1/artwork/"+hash+"?size=96").WantProblem(404, "not_found")
}

// s28CheckArtwork: granted gets every rendition with immutable caching and a
// 304 on revalidation; other gets 404 as for an unknown hash.
func s28CheckArtwork(t testing.TB, granted, other *harness.Client, hash, what string) {
	t.Helper()
	for _, size := range []string{"96", "300", "1200"} {
		r := granted.Get(t, "/v1/artwork/"+hash+"?size="+size).Want(200)
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "image/jpeg") || len(r.Body) < 100 || r.Body[0] != 0xff || r.Body[1] != 0xd8 {
			t.Errorf("%s size %s: %s, %d bytes", what, size, r.Header.Get("Content-Type"), len(r.Body))
		}
		if !strings.HasPrefix(r.ETag(), hash+"-") || !strings.Contains(r.Header.Get("Cache-Control"), "immutable") {
			t.Errorf("%s size %s: ETag %q Cache-Control %q", what, size, r.Header.Get("ETag"), r.Header.Get("Cache-Control"))
		}
		granted.Get(t, "/v1/artwork/"+hash+"?size="+size, harness.Header("If-None-Match", r.Header.Get("ETag"))).Want(304)
	}
	other.Get(t, "/v1/artwork/"+hash).WantProblem(404, "not_found")
	other.Get(t, "/v1/artwork/"+strings.Repeat("0", 64)).WantProblem(404, "not_found")
}
