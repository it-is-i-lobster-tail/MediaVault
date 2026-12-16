package podfeed

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHostileFeeds(t *testing.T) {
	laughs := `<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lol"><!ENTITY lol2 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;"><!ENTITY lol3 "&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;">]><rss version="2.0"><channel><title>&lol3;</title></channel></rss>`
	external := `<?xml version="1.0"?><!DOCTYPE rss [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><rss version="2.0"><channel><title>&xxe;</title></channel></rss>`
	parameter := `<?xml version="1.0"?><!DOCTYPE rss [<!ENTITY % remote SYSTEM "https://evil.example.com/x.dtd">%remote;]><rss version="2.0"><channel><title>x</title></channel></rss>`
	undefined := `<rss version="2.0"><channel><title>&undefined;</title></channel></rss>`
	xinclude := `<rss version="2.0" xmlns:xi="http://www.w3.org/2001/XInclude"><channel><title>t</title><xi:include href="file:///etc/passwd" parse="text"/></channel></rss>`
	stylesheet := `<?xml version="1.0"?><?xml-stylesheet href="https://evil.example.com/x.xsl"?><rss version="2.0"><channel><title>t</title></channel></rss>`
	var many strings.Builder
	many.WriteString(`<rss version="2.0"><channel><title>Many</title>`)
	for i := range MaxEntries + 1 {
		fmt.Fprintf(&many, `<item><guid>g%d</guid></item>`, i)
	}
	many.WriteString(`</channel></rss>`)
	attrs := `<rss version="2.0"><channel><title>t</title><item ` + strings.Repeat(`a="1" `, 0) + func() string {
		var b strings.Builder
		for i := range 60 {
			fmt.Fprintf(&b, `a%d="x" `, i)
		}
		return b.String()
	}() + `><guid>x</guid></item></channel></rss>`
	for name, s := range map[string]string{
		"billion laughs":        laughs,
		"external entity":       external,
		"parameter entity":      parameter,
		"undefined entity":      undefined,
		"huge item count":       many.String(),
		"too many attributes":   attrs,
		"deep nesting":          `<rss version="2.0"><channel><title>t</title>` + strings.Repeat("<a>", 40) + strings.Repeat("</a>", 40) + `</channel></rss>`,
		"stylesheet":            stylesheet,
		"atom not rss":          `<feed xmlns="http://www.w3.org/2005/Atom"><title>t</title></feed>`,
		"rss 0.91":              `<rss version="0.91"><channel><title>t</title></channel></rss>`,
		"two roots":             `<rss version="2.0"><channel><title>t</title></channel></rss><rss version="2.0"/>`,
		"trailing text":         `<rss version="2.0"><channel><title>t</title></channel></rss>junk`,
		"unterminated":          `<rss version="2.0"><channel><title>t</title>`,
		"invalid utf8":          "<rss version=\"2.0\"><channel><title>\xff\xfe</title></channel></rss>",
		"no title":              `<rss version="2.0"><channel></channel></rss>`,
		"duplicate guid":        `<rss version="2.0"><channel><title>t</title><item><guid>a</guid></item><item><guid>a</guid></item></channel></rss>`,
		"conflicting guids":     `<rss version="2.0"><channel><title>t</title><item><guid>a</guid><guid>b</guid></item></channel></rss>`,
		"control char guid":     "<rss version=\"2.0\"><channel><title>t</title><item><guid>a\x01b</guid></item></channel></rss>",
		"oversized field":       `<rss version="2.0"><channel><title>` + strings.Repeat("t", 9000) + `</title></channel></rss>`,
		"query enclosure no id": `<rss version="2.0"><channel><title>t</title><item><enclosure url="https://cdn.example.com/a.mp3?u=1" type="audio/mpeg"/></item></channel></rss>`,
	} {
		if _, e := Parse(strings.NewReader(s)); e == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if xi, e := Parse(strings.NewReader(xinclude)); e != nil || xi.Title != "t" {
		// XInclude is inert: encoding/xml never processes it, and the element
		// is ignored. Accepting it is fine as long as nothing is fetched.
		t.Errorf("xinclude: %v", e)
	}
}

func TestHostileFeedValuesAreNormalised(t *testing.T) {
	s := `<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>t</title><ttl>999999999999</ttl>
<itunes:image href="javascript:alert(1)"/>
<item><guid>bad-date</guid><title>x</title><pubDate>Someday, 99 Foo 99999</pubDate><itunes:duration>-5</itunes:duration>
<enclosure url="https://cdn.example.com/a.mp3" length="-1" type="audio/mpeg"/></item>
<item><guid>huge-length</guid><pubDate>Mon, 7 Dec 3026 01:30:00 +0000</pubDate><itunes:duration>99999999:00:00</itunes:duration>
<enclosure url="https://cdn.example.com/b.mp3" length="999999999999999999999999" type="audio/mpeg"/></item>
<item><guid>two-enclosures</guid><enclosure url="https://cdn.example.com/c.mp3" type="audio/mpeg"/><enclosure url="https://cdn.example.com/d.mp3" type="audio/mpeg"/></item>
<item><guid>video</guid><enclosure url="https://cdn.example.com/e.mp4" type="video/mp4"/></item>
<item><guid>script</guid><title>&lt;script&gt;alert(1)&lt;/script&gt;Hello https://tracker.example.com/x</title><enclosure url="https://cdn.example.com/f.mp3&#13;&#10;Host: evil" type="audio/mpeg"/></item>
</channel></rss>`
	f, e := Parse(strings.NewReader(s))
	if e != nil {
		t.Fatal(e)
	}
	if f.TTL != 7*24*time.Hour {
		t.Errorf("ttl %v", f.TTL)
	}
	byKey := map[string]Item{}
	for _, it := range f.Items {
		byKey[it.Key] = it
	}
	if it := byKey[ItemKey("bad-date", "")]; it.Published != "" || it.DurationMS != 0 || it.Status != "pending" {
		t.Errorf("bad date item %+v", it)
	}
	if it := byKey[ItemKey("huge-length", "")]; it.Published != "" || it.DurationMS != 0 || it.Status != "pending" {
		t.Errorf("huge item %+v", it)
	}
	if it := byKey[ItemKey("two-enclosures", "")]; it.Status != "blocked" || it.Enclosure != "" {
		t.Errorf("ambiguous enclosures %+v", it)
	}
	if it := byKey[ItemKey("video", "")]; it.Status != "unsupported" {
		t.Errorf("video %+v", it)
	}
	if it := byKey[ItemKey("script", "")]; it.Status != "unsupported" || strings.Contains(it.Title, "<") {
		t.Errorf("header-injection enclosure or markup kept: %+v", it)
	}
	// A javascript: cover URL is parsed but can never be fetched.
	if f.Artwork != "javascript:alert(1)" {
		t.Errorf("artwork %q", f.Artwork)
	}
	if u := mustURL(t, f.Artwork); validatePublicURL(u, nil) == nil {
		t.Error("javascript artwork URL passes public validation")
	}
	b := Batch{Version: 1, Source: "s", Generation: 1, ID: "b", Title: f.Title}
	for _, it := range f.Items {
		b.Episodes = append(b.Episodes, it.Episode)
	}
	if e := b.validate(true); e != nil {
		t.Fatalf("parsed hostile values produce an invalid batch: %v", e)
	}
}

func TestLongDescriptionIsTruncatedNotFatal(t *testing.T) {
	long := strings.Replace(feedXML, `&lt;b&gt;hi&lt;/b&gt; &amp; fiction`, strings.Repeat("notes ", 5000), 1)
	f, e := Parse(strings.NewReader(long))
	if e != nil {
		t.Fatal(e)
	}
	if n := len(f.Items[0].Notes); n == 0 || n > 2048 {
		t.Fatalf("notes length %d", n)
	}
	// Titles are still a hard limit.
	if _, e := Parse(strings.NewReader(strings.Replace(feedXML, "Episode One", strings.Repeat("x", 8193), 1))); e == nil {
		t.Fatal("oversized title accepted")
	}
}

func TestChannelArtworkSources(t *testing.T) {
	for _, c := range []struct{ feed, want string }{
		{`<rss version="2.0"><channel><title>t</title><image><url>https://img.example.com/a.png</url><title>x</title></image></channel></rss>`, "https://img.example.com/a.png"},
		{`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>t</title><image><url>https://img.example.com/a.png</url></image><itunes:image href="https://img.example.com/b.jpg"/></channel></rss>`, "https://img.example.com/b.jpg"},
		{`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>t</title><item><guid>g</guid><itunes:image href="https://img.example.com/ep.jpg"/></item></channel></rss>`, ""},
	} {
		f, e := Parse(strings.NewReader(c.feed))
		if e != nil || f.Artwork != c.want {
			t.Errorf("artwork %q (%v) want %q", f.Artwork, e, c.want)
		}
	}
}

// FuzzParse checks the feed parser never panics and that whatever it accepts
// still satisfies the staged batch contract.
func FuzzParse(f *testing.F) {
	f.Add([]byte(feedXML))
	f.Add([]byte(publicFeed))
	f.Add([]byte(`<rss version="2.0"><channel><title>t</title><item><guid>a</guid><enclosure url="https://a.example.com/x.mp3" type="audio/mpeg"/></item></channel></rss>`))
	f.Add([]byte(`<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a "b">]><rss version="2.0"/>`))
	f.Add([]byte(`<rss version="2.0"><channel><title><![CDATA[x]]></title><image><url>https://i.example.com/a.png</url></image></channel></rss>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxFeed+1 {
			return
		}
		feed, e := Parse(strings.NewReader(string(data)))
		if e != nil {
			return
		}
		if feed.Title == "" || len(feed.Title) > 512 || len(feed.Publisher) > 512 || len(feed.Items) > MaxEntries || feed.TTL < 0 || feed.TTL > 7*24*time.Hour || len(feed.Artwork) > 4096 || strings.ContainsAny(feed.Artwork, "\r\n\x00") {
			t.Fatalf("invariant broken: %+v", feed)
		}
		b := Batch{Version: 1, Source: "fuzz", Generation: 1, ID: "fuzz-1", Title: feed.Title, Publisher: feed.Publisher}
		for _, it := range feed.Items {
			if (it.Status == "pending") != (it.Enclosure != "") || strings.ContainsAny(it.Enclosure, "\r\n") {
				t.Fatalf("enclosure/status mismatch: %+v", it)
			}
			b.Episodes = append(b.Episodes, it.Episode)
		}
		if e := b.validate(true); e != nil {
			t.Fatalf("accepted feed yields invalid batch: %v", e)
		}
	})
}
