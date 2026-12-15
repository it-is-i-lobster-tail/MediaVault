//go:build neptone_system

package e2e

import (
	"io"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

// syncResult is a complete pass over GET /v1/sync.
type syncResult struct {
	Changes  []harness.M
	Cursor   string
	Snapshot bool // the first page was a full snapshot
	Pages    int
}

// syncAll pages /v1/sync from cursor ("" for a snapshot) until has_more is
// false and returns every change and the last cursor.
func syncAll(t testing.TB, c *harness.Client, cursor, kinds string) syncResult {
	t.Helper()
	var r syncResult
	for i := 0; i < 200; i++ {
		q := url.Values{}
		q.Set("limit", "500")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if kinds != "" {
			q.Set("kinds", kinds)
		}
		m := c.Get(t, "/v1/sync?"+strings.ReplaceAll(q.Encode(), "%2C", ",")).Want(200).M()
		if i == 0 {
			r.Snapshot = m.B("full_snapshot")
		}
		r.Pages++
		r.Changes = append(r.Changes, m.Ms("changes")...)
		cursor = m.S("next_cursor")
		if cursor == "" {
			t.Fatalf("sync returned an empty next_cursor (must never be empty)")
		}
		if !m.B("has_more") {
			r.Cursor = cursor
			return r
		}
	}
	t.Fatal("sync: more than 200 pages")
	return r
}

// find returns the last change for kind/id (changes for one id may repeat).
func (r syncResult) find(kind, id string) harness.M {
	var out harness.M
	for _, c := range r.Changes {
		if c.S("kind") == kind && c.S("id") == id {
			out = c
		}
	}
	return out
}

// ids lists the ids of upserts of kind.
func (r syncResult) upserts(kind string) map[string]bool {
	out := map[string]bool{}
	for _, c := range r.Changes {
		if c.S("kind") != kind {
			continue
		}
		out[c.S("id")] = c.S("op") == "upsert"
	}
	for k, v := range out {
		if !v {
			delete(out, k)
		}
	}
	return out
}

// bookByTitle finds a visible book by exact title.
func bookByTitle(t testing.TB, c *harness.Client, title string) harness.M {
	t.Helper()
	for _, b := range pages(t, c, "/v1/books?q="+url.QueryEscape(title), "books") {
		if b.S("title") == title {
			return b
		}
	}
	return nil
}

// trackByTitle finds a visible music track by exact title.
func trackByTitle(t testing.TB, c *harness.Client, title string) harness.M {
	t.Helper()
	for _, tr := range pages(t, c, "/v1/music/tracks", "tracks") {
		if tr.S("title") == title {
			return tr
		}
	}
	return nil
}

// streamCut opens a streaming GET, reads the first bytes, runs cut, then
// drains the rest. It reports whether the stream ended early (error or
// short body). Small fixture files can be fully buffered in socket buffers
// before cut runs, in which case the cut is not observable on the wire.
func streamCut(t testing.TB, c *harness.Client, path string, cut func()) (cutObserved bool, total int64, got int64) {
	t.Helper()
	r := c.Get(t, path, harness.Stream(), harness.Timeout(30*time.Second))
	r.Want(200)
	total, _ = strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
	buf := make([]byte, 1024)
	n, _ := io.ReadFull(r.Stream, buf)
	cut()
	rest, e := io.Copy(io.Discard, r.Stream)
	r.Stream.Close()
	got = int64(n) + rest
	return e != nil || (total > 0 && got < total), total, got
}

func waitFor(t testing.TB, d time.Duration, what string, f func() bool) {
	t.Helper()
	harness.Eventually(t, d, what, f)
}

// largestTrack is the visible music track (in lib, or anywhere when lib is
// "") with the most audio by duration x bitrate: the best candidate for a
// stream that is still running when something cuts it. Catalog-driven, so
// it works on every fixture set.
func largestTrack(t testing.TB, c *harness.Client, lib string) harness.M {
	t.Helper()
	path := "/v1/music/tracks"
	if lib != "" {
		path += "?library=" + url.QueryEscape(lib)
	}
	var best harness.M
	for _, tr := range pages(t, c, path, "tracks") {
		if best == nil || tr.N("duration_ms")*tr.N("bitrate_kbps") > best.N("duration_ms")*best.N("bitrate_kbps") {
			best = tr
		}
	}
	if best == nil {
		t.Fatalf("no music track visible in %s", path)
	}
	return best
}
