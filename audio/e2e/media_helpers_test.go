//go:build neptone_system

package e2e

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

// Fixture names of the synthetic set (fixtures/MANIFEST.json).
const (
	albumFormatMatrix = "Format Matrix"
	albumCompilation  = "Synthetic Compilation"
	albumGapless      = "Gapless"
	bookChaptered     = "Chaptered Book"
	bookTwoPart       = "Two Part Book"
	bookMixed         = "Mixed Book"
	albumMixedSingle  = "Mixed Single"
)

// mediaAlbum pages /v1/albums (optionally filtered) and returns the album
// with title, failing when absent.
func mediaAlbum(t testing.TB, c *harness.Client, query, title string) harness.M {
	t.Helper()
	path := "/v1/albums"
	if query != "" {
		path += "?" + query
	}
	for _, a := range pages(t, c, path, "albums") {
		if a.S("title") == title {
			return a
		}
	}
	t.Fatalf("album %q not listed by %s", title, path)
	return nil
}

// mediaBook pages /v1/books (legacy cursor) and returns the book.
func mediaBook(t testing.TB, c *harness.Client, query, title string) harness.M {
	t.Helper()
	for _, b := range mediaLegacyPages(t, c, "/v1/books", query, "books") {
		if b.S("title") == title {
			return b
		}
	}
	t.Fatalf("book %q not listed", title)
	return nil
}

// mediaLegacyPages pages a list that uses the last id as its cursor.
func mediaLegacyPages(t testing.TB, c *harness.Client, path, query, key string) []harness.M {
	t.Helper()
	var out []harness.M
	cursor := ""
	for i := 0; i < 100; i++ {
		q := url.Values{}
		if query != "" {
			q, _ = url.ParseQuery(query)
		}
		q.Set("limit", "100")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		m := c.Get(t, path+"?"+q.Encode()).Want(200).M()
		out = append(out, m.Ms(key)...)
		cursor = m.S("next_cursor")
		if cursor == "" {
			return out
		}
	}
	t.Fatalf("%s: more than 100 pages", path)
	return nil
}

// mediaContentTypes lists acceptable original Content-Types per container.
var mediaContentTypes = map[string][]string{
	"flac": {"audio/flac", "audio/x-flac"},
	"mp3":  {"audio/mpeg"},
	"ogg":  {"audio/ogg"},
	"m4a":  {"audio/mp4", "audio/x-m4a", "audio/m4a"},
	"m4b":  {"audio/mp4", "audio/x-m4b", "audio/m4b"},
	"wav":  {"audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave"},
}

func mediaContainer(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return ""
	}
	ext := strings.ToLower(name[i+1:])
	if ext == "opus" {
		return "ogg"
	}
	return ext
}

// mediaCheckOriginal exercises the complete-file semantics of an audio
// route for an original: full body digest, single ranges, suffix ranges,
// unsatisfiable and multiple ranges, If-None-Match, If-Range, HEAD.
// It returns the full body.
func mediaCheckOriginal(t testing.TB, c *harness.Client, path, digest, container string) []byte {
	t.Helper()
	full := c.Get(t, path).Want(200)
	if got := sha(full.Body); got != digest {
		t.Errorf("%s: body SHA-256 %s, want %s", path, got, digest)
	}
	if full.ETag() != digest {
		t.Errorf("%s: ETag %q, want the quoted digest", path, full.Header.Get("ETag"))
	}
	if full.Header.Get("Accept-Ranges") != "bytes" || full.Header.Get("Content-Length") != strconv.Itoa(len(full.Body)) {
		t.Errorf("%s: Accept-Ranges %q Content-Length %q (body %d)", path, full.Header.Get("Accept-Ranges"), full.Header.Get("Content-Length"), len(full.Body))
	}
	if st := full.Header.Get("X-Neptone-Representation-State"); st != "" && st != "cached" {
		t.Errorf("%s: representation state %q on an original", path, st)
	}
	if want, ok := mediaContentTypes[container]; ok {
		ct := full.Header.Get("Content-Type")
		okType := false
		for _, w := range want {
			if strings.HasPrefix(ct, w) {
				okType = true
			}
		}
		if !okType {
			t.Errorf("%s: Content-Type %q for a %s file", path, ct, container)
		}
	}
	n := len(full.Body)
	if n < 400 {
		t.Fatalf("%s: suspiciously small file (%d bytes)", path, n)
	}
	mid := c.Get(t, path, harness.Range("bytes=100-299")).Want(206)
	if string(mid.Body) != string(full.Body[100:300]) || mid.Header.Get("Content-Range") != fmt.Sprintf("bytes 100-299/%d", n) {
		t.Errorf("%s: range 100-299 -> Content-Range %q, %d bytes", path, mid.Header.Get("Content-Range"), len(mid.Body))
	}
	tail := c.Get(t, path, harness.Range("bytes=-64")).Want(206)
	if string(tail.Body) != string(full.Body[n-64:]) {
		t.Errorf("%s: suffix range returned the wrong bytes", path)
	}
	open := c.Get(t, path, harness.Range(fmt.Sprintf("bytes=%d-", n-10))).Want(206)
	if len(open.Body) != 10 {
		t.Errorf("%s: open range returned %d bytes, want 10", path, len(open.Body))
	}
	c.Get(t, path, harness.Range(fmt.Sprintf("bytes=%d-", n+10))).Want(416)
	c.Get(t, path, harness.Range("bytes=0-9,20-29")).WantProblem(416, "single_range_only")
	c.Get(t, path, harness.IfNoneMatch(digest)).Want(304)
	stale := c.Get(t, path, harness.Range("bytes=0-9"), harness.Header("If-Range", `"`+strings.Repeat("0", 64)+`"`)).Want(200)
	if len(stale.Body) != n {
		t.Errorf("%s: If-Range mismatch returned %d bytes, want the full %d", path, len(stale.Body), n)
	}
	head := c.Head(t, path).Want(200)
	if len(head.Body) != 0 || head.Header.Get("Content-Length") != strconv.Itoa(n) || head.ETag() != digest {
		t.Errorf("%s: HEAD body %d, Content-Length %q, ETag %q", path, len(head.Body), head.Header.Get("Content-Length"), head.ETag())
	}
	return full.Body
}

// mediaWaitDownload long-polls a download until pred holds or timeout passes.
func mediaWaitDownload(t testing.TB, c *harness.Client, id string, timeout time.Duration, what string, pred func(harness.M) bool) harness.M {
	t.Helper()
	deadline := time.Now().Add(timeout)
	r := c.Get(t, "/v1/me/downloads/"+id).Want(200)
	for {
		m := r.M()
		if pred(m) {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("download %s: %s not reached in %s; last: %s", id, what, timeout, r.Body)
		}
		r = c.Get(t, "/v1/me/downloads/"+id+"?wait=10", harness.IfNoneMatch(r.ETag()), harness.Timeout(30*time.Second)).Want(200, 304)
		if r.Status == 304 {
			r = c.Get(t, "/v1/me/downloads/"+id, harness.Quiet()).Want(200)
		}
	}
}

func mediaKindsOf(items []harness.M) map[string]int {
	k := map[string]int{}
	for _, it := range items {
		k[it.S("kind")]++
	}
	return k
}
