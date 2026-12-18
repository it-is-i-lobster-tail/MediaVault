package podfeed

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// liveFeeds are genuinely public-domain or Creative Commons podcast feeds,
// checked on 2026-12-13.
var liveFeeds = []struct{ id, feed, licence string }{
	// LibriVox per-book podcast, "Adventures of Huckleberry Finn" (Mark Twain).
	// LibriVox: "all our recordings are public domain" (librivox.org/pages/public-domain/).
	// Enclosures redirect through www.archive.org to an Internet Archive data node.
	{"librivox-huck-finn", "https://librivox.org/rss/59", "public domain (LibriVox)"},
	// Internet Archive collection feed for LibriVox recordings, hosted on
	// archive.org; each item carries creativeCommons:license
	// http://creativecommons.org/publicdomain/mark/1.0/.
	{"archive-librivox", "https://archive.org/services/collection-rss.php?collection=librivoxaudio", "Public Domain Mark 1.0"},
	// Hacker Public Radio: "Our shows are by default released under a Creative
	// Commons Attribution-ShareAlike 4.0 International (CC BY-SA 4.0) license"
	// (hackerpublicradio.org/about.html). Enclosures go through a ccdn.php
	// redirect prefix to archive.org.
	{"hacker-public-radio", "https://hackerpublicradio.org/hpr_mp3_rss.php", "CC BY-SA 4.0"},
}

var liveEnclosure = regexp.MustCompile(`<enclosure url="([^"]+)" length="([0-9]+)"`)

// TestLivePublicFeeds talks to the real internet with production options
// (system roots, real DNS, no test overrides). It is opt-in and never runs in CI:
//
//	MEDIAVAULT_TEST_LIVE_FEEDS=1 go test -run TestLivePublicFeeds -v ./internal/podfeed/
func TestLivePublicFeeds(t *testing.T) {
	if os.Getenv("MEDIAVAULT_TEST_LIVE_FEEDS") != "1" {
		t.Skip("set MEDIAVAULT_TEST_LIVE_FEEDS=1 to fetch real public feeds")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	opts := defaultPublicOptions()
	limiter := newHostLimiter(opts.minInterval)
	report := &runReport{Version: 1}
	var hprRaw []byte
	var hpr *publicFetcher
	for _, lf := range liveFeeds {
		src := Source{ID: lf.id, Mode: ModePublic, Feed: lf.feed}
		if e := validateSource(src, nil); e != nil {
			t.Fatalf("%s: %v", lf.id, e)
		}
		f := newPublicFetcher(src, opts, limiter, report)
		resp, e := f.getFeed(ctx, mustURL(t, lf.feed), "", "")
		if e != nil {
			t.Errorf("%s: fetch: %v", lf.id, e)
			continue
		}
		raw, e := io.ReadAll(io.LimitReader(resp.Body, MaxFeed+1))
		resp.Body.Close()
		if e != nil {
			t.Errorf("%s: read: %v", lf.id, e)
			continue
		}
		feed, e := Parse(bytes.NewReader(raw))
		if e != nil {
			t.Errorf("%s: parse: %v", lf.id, e)
			continue
		}
		pending := 0
		for _, it := range feed.Items {
			if it.Status == "pending" {
				pending++
			}
		}
		t.Logf("%s (%s): %q, %d bytes, %d items, %d fetchable enclosures, artwork %q", lf.id, lf.licence, feed.Title, len(raw), len(feed.Items), pending, feed.Artwork)
		if len(feed.Items) == 0 {
			t.Errorf("%s: no items", lf.id)
		}
		if lf.id == "hacker-public-radio" {
			hprRaw, hpr = raw, f
		}
	}
	// Download exactly one small enclosure: the smallest declared HPR episode
	// under 12 MiB, through its redirect prefix, with the size cap enforced.
	if hpr != nil {
		var best string
		bestLen := int64(12 << 20)
		for _, m := range liveEnclosure.FindAllSubmatch(hprRaw, -1) {
			n, _ := strconv.ParseInt(string(m[2]), 10, 64)
			if n > 64<<10 && n < bestLen {
				best, bestLen = string(m[1]), n
			}
		}
		if best == "" {
			t.Error("no small HPR enclosure found")
		} else {
			u, _ := url.Parse(best)
			dir := t.TempDir()
			d, n, e := stageAudio(ctx, hpr, u, dir, "episode.audio", 12<<20)
			if e != nil {
				t.Errorf("enclosure: %v", e)
			} else {
				t.Logf("enclosure: %d bytes (declared %d), sha256 %s", n, bestLen, d)
				if ffprobe, err := exec.LookPath("ffprobe"); err == nil && runtime.GOOS == "linux" {
					r, _ := os.OpenRoot(dir)
					var ep Episode
					if e := inspectMedia(ctx, r, "episode.audio", ffprobe, &ep); e != nil {
						t.Errorf("inspection: %v", e)
					} else {
						t.Logf("inspected: codec %s, %d ms", ep.Codec, ep.DurationMS)
					}
					r.Close()
				}
			}
		}
	}
	for _, r := range report.snapshot() {
		t.Logf("fetch %-9s %-28s hop=%d status=%d %s %s %s", r.Kind, r.Host, r.Hop, r.Status, r.TLSVersion, r.Group, r.Error)
		if r.Status != 0 && r.TLSVersion == "" {
			t.Errorf("TLS not recorded: %+v", r)
		}
	}
}
