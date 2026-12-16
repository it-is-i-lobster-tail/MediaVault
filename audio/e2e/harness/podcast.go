//go:build neptone_system

package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// resetCollectorSchedule clears next/paused in the private checkpoints of
// the given sources (as root in a throwaway container; ownership is kept).
// The collector is never running while this happens: callers hold
// PodcastMu.
func (h *H) resetCollectorSchedule(ids ...string) {
	h.T.Helper()
	var b strings.Builder
	for _, id := range ids {
		if !strings.ContainsFunc(id, func(r rune) bool {
			return !(r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
		}) {
			// Only the top-level schedule fields; the per-episode retry times in
			// the ledger use the same key, but a reset should retry those too.
			fmt.Fprintf(&b, `f=/v/%s.json; if [ -f "$f" ]; then sed -i -E 's/"next":[0-9]+/"next":0/g; s/"paused":true/"paused":false/g; s/"failures":[0-9]+,?//g; s/,}/}/g' "$f" && chown 65532:65532 "$f"; fi;`, id)
		}
	}
	if b.Len() == 0 {
		return
	}
	if out, e := h.VolumeShell("collector-state", false, b.String()); e != nil {
		h.T.Fatalf("reset collector schedule: %v %s", e, out)
	}
}

// Checkpoint returns a source's private collector checkpoint (nil if none).
func (h *H) Checkpoint(source string) M {
	raw, e := h.ReadVolumeFile("collector-state", source+".json")
	if e != nil {
		return nil
	}
	var m M
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// Reservation returns the API's current audio reservation for a source.
func (h *H) Reservation(source string) M {
	raw, e := h.ReadVolumeFile("podcast-requests", source+".json")
	if e != nil {
		return nil
	}
	var m M
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// FeedItem is one RSS item for RSS.
type FeedItem struct {
	GUID      string
	Title     string
	Notes     string
	Published time.Time
	Enclosure string // URL; empty for no enclosure
	Type      string // enclosure type (default audio/mpeg)
	Duration  string // itunes:duration
}

// RSS renders a minimal RSS 2.0 podcast feed.
func RSS(title, publisher string, items []FeedItem) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>`)
	fmt.Fprintf(&b, "<title>%s</title>", html.EscapeString(title))
	if publisher != "" {
		fmt.Fprintf(&b, "<itunes:author>%s</itunes:author>", html.EscapeString(publisher))
	}
	for _, it := range items {
		b.WriteString("\n<item>")
		if it.GUID != "" {
			fmt.Fprintf(&b, `<guid isPermaLink="false">%s</guid>`, html.EscapeString(it.GUID))
		}
		fmt.Fprintf(&b, "<title>%s</title>", html.EscapeString(it.Title))
		if it.Notes != "" {
			fmt.Fprintf(&b, "<description>%s</description>", html.EscapeString(it.Notes))
		}
		if !it.Published.IsZero() {
			fmt.Fprintf(&b, "<pubDate>%s</pubDate>", it.Published.UTC().Format(time.RFC1123Z))
		}
		if it.Duration != "" {
			fmt.Fprintf(&b, "<itunes:duration>%s</itunes:duration>", it.Duration)
		}
		if it.Enclosure != "" {
			t := it.Type
			if t == "" {
				t = "audio/mpeg"
			}
			fmt.Fprintf(&b, `<enclosure url="%s" type="%s" length="1"/>`, html.EscapeString(it.Enclosure), t)
		}
		b.WriteString("</item>")
	}
	b.WriteString("\n</channel></rss>\n")
	return []byte(b.String())
}

// FixtureMP3 returns a fixture podcast episode (3 s MP3) with an ID3v1 tag
// carrying tag, so each call with a different tag has a distinct digest.
func (h *H) FixtureMP3(tag string) []byte {
	h.T.Helper()
	b, e := os.ReadFile(filepath.Join(h.Env.Work, "podcast-fixtures", "synthetic-gen1", "audio", "episode-1.mp3"))
	if e != nil {
		h.T.Fatalf("podcast fixture: %v", e)
	}
	id3 := make([]byte, 128)
	copy(id3, "TAG")
	copy(id3[3:33], tag)
	copy(id3[33:63], "Neptone System Tests")
	id3[127] = 255
	return append(b, id3...)
}

// FeedAccept is one TCP connection feedhost accepted.
type FeedAccept struct {
	TimeMS   int64  `json:"t"`
	Listener string `json:"listener"`
	Remote   string `json:"remote"`
}

// FeedAccepts returns the connections feedhost accepted since t.
func (h *H) FeedAccepts(since time.Time) []FeedAccept {
	return h.FeedAcceptsBetween(since, time.Now().Add(time.Hour))
}

// FeedAcceptsDuring returns the connections feedhost accepted while a
// collector run was in progress.
func (h *H) FeedAcceptsDuring(r CollectResult) []FeedAccept {
	return h.FeedAcceptsBetween(r.Started, r.Finished)
}

// FeedAcceptsBetween returns the connections feedhost accepted in [from, to].
func (h *H) FeedAcceptsBetween(from, to time.Time) []FeedAccept {
	f, e := os.Open(filepath.Join(h.Env.Feeds, "requests.jsonl"))
	if e != nil {
		return nil
	}
	defer f.Close()
	var out []FeedAccept
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r struct {
			FeedAccept
			Event string `json:"event"`
		}
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Event == "accept" && r.TimeMS >= from.UnixMilli() && r.TimeMS <= to.UnixMilli() {
			out = append(out, r.FeedAccept)
		}
	}
	return out
}

// Tail returns the last n lines of s.
func Tail(s string, n int) string { return tail(s, n) }
