package podfeed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseEpisodeImage(t *testing.T) {
	feed := `<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>S</title>
<itunes:image href="https://img.example.com/cover.png"/>
<item><guid>a</guid><title>A</title><itunes:image href=" https://img.example.com/a.png "/></item>
<item><guid>b</guid><title>B</title></item>
<item><guid>c</guid><title>C</title><itunes:image href="https://img.example.com/c&#10;.png"/></item>
</channel></rss>`
	f, e := Parse(strings.NewReader(feed))
	if e != nil {
		t.Fatal(e)
	}
	if f.Artwork != "https://img.example.com/cover.png" || len(f.Items) != 3 || f.Items[0].Image != "https://img.example.com/a.png" || f.Items[1].Image != "" || f.Items[2].Image != "" {
		t.Fatalf("images: %q %+v", f.Artwork, f.Items)
	}
}

// TestPublicEpisodeArtwork stages episode images: a redirect is followed, an
// image equal to the show cover is not fetched, oversize and wrong-type
// images are dropped (and backed off) without failing the batch, a shared URL
// is fetched once, and at most MaxEpisodeArtwork fetches happen per run.
func TestPublicEpisodeArtwork(t *testing.T) {
	linuxOnly(t)
	l := newLab(t)
	two, six, seven := pngBytes(t), append(pngBytes(t), 6), append(pngBytes(t), 7)
	item := func(n int, img string) string {
		return fmt.Sprintf(`<item><guid>e%d</guid><title>E%d</title><pubDate>Mon, %d Dec 2026 01:30:00 +0000</pubDate><itunes:image href="https://img.example.com/%s"/></item>`, n, n, 20-n, img)
	}
	var mu sync.Mutex
	version := "v1"
	hits := map[string]int{}
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		v := version
		mu.Unlock()
		w.Header().Set("ETag", `"`+v+`"`)
		io.WriteString(w, `<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Show `+v+`</title>
<itunes:image href="https://img.example.com/cover.png"/>`+item(1, "cover.png")+item(2, "redir")+item(3, "big")+item(4, "svg")+item(5, "redir")+item(6, "six.png")+item(7, "seven.png")+`</channel></rss>`)
	}))
	l.serve("img.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/cover.png", "/two.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(two)
		case "/redir":
			http.Redirect(w, r, "/two.png", http.StatusFound)
		case "/big":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(MaxArtwork+1))
			w.Write(bytes.Repeat([]byte{0}, MaxArtwork+1))
		case "/svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)
		case "/six.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(six)
		case "/seven.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(seven)
		}
	}))
	src := Source{ID: "episode-art", Mode: ModePublic, Feed: "https://feeds.example.com/f.xml"}
	stage, state, req := stageDirs(t)
	batch := func(st checkpoint) Batch {
		t.Helper()
		file, e := os.Open(filepath.Join(stage, st.LastBatch, "batch.json"))
		if e != nil {
			t.Fatal(e)
		}
		defer file.Close()
		b, e := readBatch(file, true)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	art := func(b Batch) map[string]*Artwork {
		out := map[string]*Artwork{}
		for _, ep := range b.Episodes {
			out[ep.Title] = ep.Artwork
		}
		return out
	}
	st, e := acquireWith(t.Context(), src, l.fetcher(src), checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	b := batch(st)
	got := art(b)
	if got["E1"] != nil || got["E3"] != nil || got["E4"] != nil || got["E7"] != nil {
		t.Fatalf("unexpected episode images: %+v", got)
	}
	if got["E2"] == nil || got["E2"].Digest != hashText(string(two)) || got["E5"] == nil || got["E5"].File != got["E2"].File || got["E6"] == nil || got["E6"].Digest != hashText(string(six)) {
		t.Fatalf("episode images not staged: %+v", got)
	}
	if staged, _ := os.ReadFile(filepath.Join(stage, got["E6"].File)); !bytes.Equal(staged, six) {
		t.Fatal("staged bytes differ")
	}
	mu.Lock()
	if hits["/redir"] != 1 || hits["/two.png"] != 1 || hits["/seven.png"] != 0 || hits["/big"] != 1 || hits["/svg"] != 1 {
		t.Fatalf("fetches: %v", hits)
	}
	mu.Unlock()
	if v := st.Ledger[ItemKey("e3", "")]; v.ImageFailed != 1 || v.ImageNext <= time.Now().Unix() || v.ImageURL != "" {
		t.Fatalf("oversize image not backed off: %+v", v)
	}
	// No artwork in the checkpoint ledger's episodes.
	raw, _ := json.Marshal(st.Ledger)
	if strings.Contains(string(raw), `"artwork"`) {
		t.Fatalf("artwork leaked into the ledger: %s", raw)
	}

	// The next changed feed fetches the remaining image only.
	mu.Lock()
	version = "v2"
	mu.Unlock()
	st, e = acquireWith(t.Context(), src, l.fetcher(src), st, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	got = art(batch(st))
	if got["E7"] == nil || got["E2"] != nil || got["E6"] != nil || got["E3"] != nil {
		t.Fatalf("second run images: %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["/seven.png"] != 1 || hits["/redir"] != 1 || hits["/big"] != 1 || hits["/six.png"] != 1 {
		t.Fatalf("second run fetches: %v", hits)
	}
}

// TestInspectEpisodeArtwork: a staged episode image whose bytes do not match
// its digest corrupts the batch; one that is not the declared type is
// dropped and the batch still reports.
func TestInspectEpisodeArtwork(t *testing.T) {
	linuxOnly(t)
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	stage, reports := t.TempDir(), t.TempDir()
	good := pngBytes(t)
	write := func(id string, body []byte, art Artwork) {
		if e := os.MkdirAll(filepath.Join(stage, id), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(stage, id, "image"), body, 0600); e != nil {
			t.Fatal(e)
		}
		b := Batch{Version: 1, Source: "s", Generation: 1, ID: id, Title: "T", Episodes: []Episode{{Key: "k", Title: "E", Status: "pending", Artwork: &art}}}
		if e := atomicJSON(filepath.Join(stage, id), "batch.json", b); e != nil {
			t.Fatal(e)
		}
	}
	write("tampered", good, Artwork{File: "tampered/image", Digest: hashText("other"), Bytes: int64(len(good)), Type: "image/png"})
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	write("disguised", svg, Artwork{File: "disguised/image", Digest: hashText(string(svg)), Bytes: int64(len(svg)), Type: "image/png"})
	e = Inspect(t.Context(), stage, reports, ffprobe)
	if e == nil || !strings.Contains(e.Error(), "tampered: batch_inspection_rejected") {
		t.Fatalf("tampered image accepted: %v", e)
	}
	if _, e := os.Stat(filepath.Join(reports, "tampered.json")); e == nil {
		t.Fatal("tampered batch reported")
	}
	raw, e := os.ReadFile(filepath.Join(reports, "disguised.json"))
	if e != nil || strings.Contains(string(raw), `"artwork"`) {
		t.Fatalf("disguised image kept: %v %s", e, raw)
	}
}
