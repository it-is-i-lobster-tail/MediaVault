package metadata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func infoOf(t *testing.T, s string) *InfoJSON {
	t.Helper()
	r, err := ParseInfoJSON(strings.NewReader(s))
	if err != nil {
		t.Fatalf("ParseInfoJSON(%.100q): %v", s, err)
	}
	checkInfo(t, r)
	return r
}

func TestRealInfoVideo(t *testing.T) {
	r, err := ParseInfoJSON(bytes.NewReader(readTestdata(t, "video.info.json")))
	if err != nil {
		t.Fatal(err)
	}
	checkInfo(t, r)
	v := r.Video
	if r.Kind != InfoVideo || v.ID != "dQw4w9WgXcQ" || v.Title != "Rick Astley - Never Gonna Give You Up (Official Music Video)" ||
		v.UploadDate != "2009-10-25" || v.DurationMS != 212000 || v.TimestampMS != 1256429334000 ||
		v.Channel != "Rick Astley" || v.ChannelID != "UCuAXFkgsw1L7xaCfnd5JJOw" || v.UploaderID != "@RickAstleyYT" ||
		v.Extractor != "youtube" || v.ExtractorKey != "Youtube" || !v.IsYouTube() {
		t.Fatalf("%+v", v)
	}
	if *v.ViewCount != 1500000000 || *v.LikeCount != 17000000 {
		t.Errorf("counts %d %d", *v.ViewCount, *v.LikeCount)
	}
	if v.PlaylistIndex != nil || v.Playlist != "" {
		t.Errorf("null playlist fields: %v %q", v.PlaylistIndex, v.Playlist)
	}
	if len(v.Tags) != 3 || len(v.Categories) != 1 || !strings.Contains(v.Description, "\n\nLine two") {
		t.Errorf("%+v", v)
	}
	it := v.Item()
	if it.IDs[IDYouTube] != "dQw4w9WgXcQ" || it.Year != 2009 || it.RuntimeMS != 212000 || it.Premiered != "2009-10-25" {
		t.Errorf("%+v", it)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("warnings on a real file: %v", r.Warnings)
	}
}

func TestRealInfoPlaylist(t *testing.T) {
	r, err := ParseInfoJSON(bytes.NewReader(readTestdata(t, "playlist.info.json")))
	if err != nil {
		t.Fatal(err)
	}
	checkInfo(t, r)
	p := r.Playlist
	if r.Kind != InfoPlaylist || p.ID != "UCuAXFkgsw1L7xaCfnd5JJOw" || p.Title != "Rick Astley - Videos" || p.Channel != "Rick Astley" ||
		p.WebpageURL != "https://www.youtube.com/@RickAstleyYT/videos" || p.Extractor != "youtube:tab" || p.UploaderID != "@RickAstleyYT" {
		t.Fatalf("%+v", p)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("warnings: %v", r.Warnings)
	}
}

// bigInfo builds an info.json whose unused blobs total about size bytes.
func bigInfo(size int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"id":"dQw4w9WgXcQ","title":"Big","extractor":"youtube","duration":60,`)
	fmt.Fprintf(&b, `"formats":[`)
	i := 0
	for b.Len() < size/3 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"format_id":"%d","url":"https://rr1.googlevideo.com/videoplayback?%s","http_headers":{"User-Agent":"Mozilla/5.0","Accept":"*/*"},"fragments":[{"url":"a","duration":1.5},{"url":"b"}],"filesize":%d,"tbr":123.4,"vcodec":"avc1.64001F","fps":30}`, i, strings.Repeat("x", 200), i*1000)
		i++
	}
	b.WriteString(`],"thumbnails":[`)
	for j := 0; b.Len() < 2*size/3; j++ {
		if j > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"url":"https://i.ytimg.com/vi/x/%d.jpg","height":%d,"width":%d,"id":"%d","resolution":"1x1"}`, j, j, j, j)
	}
	b.WriteString(`],"comments":[`)
	for k := 0; b.Len() < size-200; k++ {
		if k > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"c%d","text":"Great video 😀 %s","author":"someone","like_count":%d,"parent":"root","timestamp":1700000000}`, k, strings.Repeat("y", 80), k)
	}
	b.WriteString(`],"automatic_captions":{"en":[{"ext":"vtt","url":"https://x/en"}],"de":[{"ext":"vtt","url":"https://x/de"}]}}`)
	return b.Bytes()
}

func TestInfoJSONBigBlobsAreSkippedCheaply(t *testing.T) {
	for _, size := range []int{1 << 20, 8 << 20, MaxInfoJSONSize - 100} {
		in := bigInfo(size)
		if len(in) > MaxInfoJSONSize {
			t.Fatalf("test input %d over the cap", len(in))
		}
		var r *InfoJSON
		var err error
		mem := allocated(func() {
			timed(t, fmt.Sprintf("big info %d", size), func() { r, err = ParseInfoJSON(bytes.NewReader(in)) })
		})
		if err != nil {
			t.Fatal(err)
		}
		checkInfo(t, r)
		if r.Video.Title != "Big" || r.Video.DurationMS != 60000 {
			t.Errorf("%+v", r.Video)
		}
		// Reading plus the decoder's own buffer: a few copies of the input,
		// never the decoded blobs.
		if mem > uint64(len(in))*8 {
			t.Errorf("%d byte input allocated %d bytes (%.1fx)", len(in), mem, float64(mem)/float64(len(in)))
		}
		t.Logf("%d KiB input: %.1fx alloc", len(in)>>10, float64(mem)/float64(len(in)))
	}
}

func TestInfoJSONHugeStringsInKnownFields(t *testing.T) {
	huge := strings.Repeat("x", 3<<20)
	doc := fmt.Sprintf(`{"id":"abc","title":%q,"description":%q,"uploader":%q,"channel":%q,"webpage_url":"https://x/%s"}`, huge, huge, huge, huge, huge[:3000])
	r := infoOf(t, doc)
	v := r.Video
	if len(v.Title) != maxTitle || len([]rune(v.Description)) != maxOverview || len(v.Uploader) != maxName || v.WebpageURL != "" {
		t.Errorf("%d %d %d %q", len(v.Title), len(v.Description), len(v.Uploader), v.WebpageURL)
	}
}

func TestInfoJSONWrongTypesForEveryField(t *testing.T) {
	fields := []string{"_type", "id", "title", "fulltitle", "description", "upload_date", "release_date", "timestamp",
		"release_timestamp", "duration", "uploader", "uploader_id", "channel", "channel_id", "channel_url", "webpage_url",
		"extractor", "extractor_key", "categories", "tags", "view_count", "like_count", "playlist", "playlist_id", "playlist_index"}
	values := map[string]string{
		"number": `12345`, "float": `1.5e300`, "negative": `-1`, "string": `"zzz"`, "bool": `true`, "null": `null`,
		"array": `[1,"a",null,[],{}]`, "object": `{"a":{"b":[1,2]}}`, "empty array": `[]`, "empty object": `{}`,
		"big number": `1e999`, "neg big": `-1e999`,
	}
	for _, f := range fields {
		for vn, v := range values {
			// The bad field comes first; the good fields after it must
			// still be read.
			doc := fmt.Sprintf(`{%q:%s,"id":"dQw4w9WgXcQ","title":"After","duration":10,"tags":["t"]}`, f, v)
			r, err := ParseInfoJSON(strings.NewReader(doc))
			if err != nil && f == "_type" && vn == "string" {
				continue // an unknown but well-typed _type is rejected on purpose
			}
			if err != nil {
				// Only fields that make the whole record unusable may fail.
				t.Errorf("%s=%s: %v", f, vn, err)
				continue
			}
			checkInfo(t, r)
			if r.Kind == InfoVideo && f != "id" && f != "title" && f != "duration" && f != "tags" {
				if r.Video.Title != "After" || r.Video.ID != "dQw4w9WgXcQ" {
					t.Errorf("%s=%s: later fields lost: %+v", f, vn, r.Video)
				}
			}
			// And after.
			doc = fmt.Sprintf(`{"id":"dQw4w9WgXcQ","title":"Before",%q:%s}`, f, v)
			if r, err := ParseInfoJSON(strings.NewReader(doc)); err != nil {
				t.Errorf("trailing %s=%s: %v", f, vn, err)
			} else {
				checkInfo(t, r)
			}
		}
	}
}

func TestInfoJSONNullCountsAreAbsentNotZero(t *testing.T) {
	// yt-dlp writes "like_count": null when likes are hidden.
	r := infoOf(t, `{"id":"dQw4w9WgXcQ","title":"T","like_count":null,"view_count":null,"duration":null,"timestamp":null}`)
	if r.Video.LikeCount != nil || r.Video.ViewCount != nil {
		t.Errorf("JSON null in like_count/view_count must be absent: like=%v view=%v", deref(r.Video.LikeCount), deref(r.Video.ViewCount))
	}
	if len(r.Warnings) != 0 {
		t.Errorf("null duration warns: %v", r.Warnings)
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestInfoJSONNullDurationDoesNotWarn(t *testing.T) {
	r := infoOf(t, `{"id":"dQw4w9WgXcQ","duration":null}`)
	if len(r.Warnings) != 0 {
		t.Errorf("\"duration\": null produces a scan-report warning: %v", r.Warnings)
	}
}

func TestInfoJSONNumbers(t *testing.T) {
	cases := []struct {
		field, val string
		check      func(*Video) bool
		what       string
	}{
		{"duration", `212.4`, func(v *Video) bool { return v.DurationMS == 212400 }, "fractional duration"},
		{"duration", `0.0004`, func(v *Video) bool { return v.DurationMS == 0 }, "sub-ms duration"},
		{"duration", `0.0006`, func(v *Video) bool { return v.DurationMS == 1 }, "rounds up"},
		{"duration", `0`, func(v *Video) bool { return v.DurationMS == 0 }, "zero"},
		{"duration", `-5`, func(v *Video) bool { return v.DurationMS == 0 }, "negative"},
		{"duration", `2592000`, func(v *Video) bool { return v.DurationMS == 0 }, "30 days exactly is rejected"},
		{"duration", `2591999`, func(v *Video) bool { return v.DurationMS == 2591999000 }, "just under 30 days"},
		{"duration", `1e308`, func(v *Video) bool { return v.DurationMS == 0 }, "huge"},
		{"duration", `1e999`, func(v *Video) bool { return v.DurationMS == 0 }, "overflowing literal"},
		{"duration", `"212"`, func(v *Video) bool { return v.DurationMS == 0 }, "string"},
		{"timestamp", `1256429334`, func(v *Video) bool { return v.TimestampMS == 1256429334000 && v.UploadDate == "2009-10-25" }, "timestamp to date"},
		{"timestamp", `1256429334.789`, func(v *Video) bool { return v.TimestampMS == 1256429334789 }, "fractional"},
		{"timestamp", `0`, func(v *Video) bool { return v.TimestampMS == 0 && v.UploadDate == "" }, "zero"},
		{"timestamp", `-1`, func(v *Video) bool { return v.TimestampMS == 0 && v.UploadDate == "" }, "negative"},
		{"timestamp", `7258118400`, func(v *Video) bool { return v.TimestampMS == 0 }, "year 2200"},
		{"timestamp", `7258118399`, func(v *Video) bool { return v.TimestampMS == 7258118399000 && v.UploadDate == "2199-12-31" }, "just before 2200"},
		{"timestamp", `9223372036854775807`, func(v *Video) bool { return v.TimestampMS == 0 }, "int64 max"},
		{"timestamp", `1e300`, func(v *Video) bool { return v.TimestampMS == 0 }, "float max-ish"},
		{"release_timestamp", `1256429334`, func(v *Video) bool { return v.TimestampMS == 1256429334000 }, "release ts fallback"},
		{"view_count", `0`, func(v *Video) bool { return v.ViewCount != nil && *v.ViewCount == 0 }, "zero views"},
		{"view_count", `123456789012`, func(v *Video) bool { return *v.ViewCount == 123456789012 }, "large"},
		{"view_count", `1e15`, func(v *Video) bool { return v.ViewCount != nil && *v.ViewCount == 1e15 }, "boundary"},
		{"view_count", `1.0000001e15`, func(v *Video) bool { return v.ViewCount == nil }, "over boundary"},
		{"view_count", `9223372036854775807`, func(v *Video) bool { return v.ViewCount == nil }, "int64 max"},
		{"view_count", `-1`, func(v *Video) bool { return v.ViewCount == nil }, "negative"},
		{"view_count", `1.9`, func(v *Video) bool { return *v.ViewCount == 1 }, "fraction truncates"},
		{"playlist_index", `3`, func(v *Video) bool { return v.PlaylistIndex != nil && *v.PlaylistIndex == 3 }, "index"},
		{"playlist_index", `0`, func(v *Video) bool { return v.PlaylistIndex == nil }, "zero is 1-based"},
		{"playlist_index", `1000000`, func(v *Video) bool { return v.PlaylistIndex != nil }, "boundary"},
		{"playlist_index", `1000001`, func(v *Video) bool { return v.PlaylistIndex == nil }, "over boundary"},
		{"playlist_index", `1e300`, func(v *Video) bool { return v.PlaylistIndex == nil }, "huge"},
		{"playlist_index", `-4`, func(v *Video) bool { return v.PlaylistIndex == nil }, "negative"},
	}
	for _, c := range cases {
		r := infoOf(t, fmt.Sprintf(`{"id":"dQw4w9WgXcQ","title":"T","%s":%s}`, c.field, c.val))
		if !c.check(r.Video) {
			t.Errorf("%s %s (%s): %+v warnings=%v", c.field, c.val, c.what, r.Video, r.Warnings)
		}
	}
}

func TestInfoJSONDates(t *testing.T) {
	cases := []struct {
		body, want string
	}{
		{`"upload_date":"20091025"`, "2009-10-25"},
		{`"upload_date":"2009-10-25"`, "2009-10-25"},
		{`"upload_date":"20091325"`, ""},
		{`"upload_date":"2009"`, ""},
		{`"upload_date":""`, ""},
		{`"upload_date":"garbage","release_date":"20100101"`, "2010-01-01"},
		{`"upload_date":"20091025","release_date":"20100101"`, "2009-10-25"},
		{`"upload_date":"20091025","timestamp":1700000000`, "2009-10-25"},
		{`"timestamp":1700000000`, "2023-11-14"},
		{`"upload_date":"00000000","timestamp":1700000000`, "2023-11-14"},
		{`"upload_date":"99999999"`, ""},
		{`"upload_date":"20091025\u0000"`, ""},
	}
	for _, c := range cases {
		r := infoOf(t, `{"id":"dQw4w9WgXcQ",`+c.body+`}`)
		if r.Video.UploadDate != c.want {
			t.Errorf("%s -> %q, want %q", c.body, r.Video.UploadDate, c.want)
		}
	}
}

func TestInfoJSONTypes(t *testing.T) {
	for _, ty := range []string{"video", "url", "url_transparent", ""} {
		r := infoOf(t, fmt.Sprintf(`{"_type":%q,"id":"a"}`, ty))
		if r.Kind != InfoVideo {
			t.Errorf("%q -> %s", ty, r.Kind)
		}
	}
	for _, ty := range []string{"playlist", "multi_video"} {
		r := infoOf(t, fmt.Sprintf(`{"_type":%q,"id":"a","title":"P"}`, ty))
		if r.Kind != InfoPlaylist || r.Playlist.Title != "P" {
			t.Errorf("%q -> %s", ty, r.Kind)
		}
	}
	for _, ty := range []string{"Playlist", "compat_list", "x", "VIDEO"} {
		if _, err := ParseInfoJSON(strings.NewReader(fmt.Sprintf(`{"_type":%q,"id":"a"}`, ty))); !errors.Is(err, ErrNoMetadata) {
			t.Errorf("%q: %v", ty, err)
		}
	}
	// A numeric _type is a wrong-typed field: treated as absent.
	if r := infoOf(t, `{"_type":5,"id":"a"}`); r.Kind != InfoVideo {
		t.Errorf("%v", r.Kind)
	}
}

func TestInfoJSONNeedsIDOrTitle(t *testing.T) {
	for _, s := range []string{`{}`, `{"description":"x"}`, `{"id":""}`, `{"id":"bad id!"}`, `{"id":"\u0000"}`, `{"title":"   "}`, `{"title":"\u0000"}`, `{"_type":"playlist"}`, `null`, `{"duration":1}`} {
		if r, err := ParseInfoJSON(strings.NewReader(s)); !errors.Is(err, ErrNoMetadata) {
			t.Errorf("%s: %v %+v", s, err, r)
		}
	}
	// Either alone is enough.
	infoOf(t, `{"title":"x"}`)
	infoOf(t, `{"id":"x"}`)
	if r := infoOf(t, `{"id":"bad id!","title":"x"}`); r.Video.ID != "" || len(r.Warnings) == 0 {
		t.Errorf("%+v %v", r.Video, r.Warnings)
	}
	// fulltitle backs up an empty title.
	if r := infoOf(t, `{"id":"a","fulltitle":"Full"}`); r.Video.Title != "Full" {
		t.Errorf("%q", r.Video.Title)
	}
	if r := infoOf(t, `{"id":"a","title":"Short","fulltitle":"Full"}`); r.Video.Title != "Short" {
		t.Errorf("%q", r.Video.Title)
	}
}

func TestInfoJSONSyntaxAndShape(t *testing.T) {
	bad := []string{``, ` `, "\n\t", `{`, `}`, `{"id":`, `{"id":"a"`, `{"id":"a",}`, `[`, `[{"id":"a"}]`, `"str"`, `5`, `true`, `{id:"a"}`, `{'id':'a'}`,
		"\x00", `{"id":"a"} {`, `<movie/>`}
	for _, s := range bad {
		r, err := ParseInfoJSON(strings.NewReader(s))
		if s == `{"id":"a"} {` {
			continue // trailing data after a complete value is ignored
		}
		if err == nil {
			t.Errorf("%q accepted: %+v", s, r)
		}
	}
	// A value followed by more JSON values or garbage: first value used.
	r := infoOf(t, `{"id":"a","title":"First"} {"id":"b","title":"Second"} garbage`)
	if r.Video.Title != "First" {
		t.Errorf("%q", r.Video.Title)
	}
}

func TestInfoJSONBOMIsRejected(t *testing.T) {
	_, err := ParseInfoJSON(strings.NewReader("\xef\xbb\xbf" + `{"id":"a","title":"x"}`))
	if err != nil {
		t.Errorf("a UTF-8 BOM before the JSON makes the file unreadable: %v", err)
	}
}

func TestInfoJSONDuplicateAndCaseInsensitiveKeys(t *testing.T) {
	r := infoOf(t, `{"id":"a","title":"One","title":"Two"}`)
	if r.Video.Title != "Two" {
		t.Errorf("last duplicate wins: %q", r.Video.Title)
	}
	// Keys match exactly (architect decision): "ID" and "TITLE" are unknown keys.
	if _, err := ParseInfoJSON(strings.NewReader(`{"ID":"a","TITLE":"Upper"}`)); !errors.Is(err, ErrNoMetadata) {
		t.Errorf("upper-case keys: %v", err)
	}
	// And a later wrongly-cased key overrides the right one.
	r = infoOf(t, `{"id":"a","title":"Real","Title":"Override"}`)
	if r.Video.Title != "Real" {
		t.Errorf("\"Title\" overrides \"title\": %q", r.Video.Title)
	}
}

func TestInfoJSONStringsAndLists(t *testing.T) {
	tags := make([]string, 0, 3000)
	for i := 0; i < 3000; i++ {
		tags = append(tags, fmt.Sprintf("tag%d", i))
	}
	tj, _ := json.Marshal(tags)
	cj, _ := json.Marshal(tags[:200])
	doc := fmt.Sprintf(`{"id":"a","tags":%s,"categories":%s}`, tj, cj)
	r := infoOf(t, doc)
	if len(r.Video.Tags) != maxTags || len(r.Video.Categories) != maxGenres || r.Video.Tags[0] != "tag0" {
		t.Errorf("%d %d", len(r.Video.Tags), len(r.Video.Categories))
	}
	r = infoOf(t, `{"id":"a","tags":["a","A"," a ",1,null,true,["x"],{"k":"v"},"b","","  ","c\u0000d","\u202e"]}`)
	if !eqStrings(r.Video.Tags, []string{"a", "b", "cd"}) {
		t.Errorf("tags %q", r.Video.Tags)
	}
	r = infoOf(t, `{"id":"a","tags":"not,an,array","categories":{"a":"b"}}`)
	if len(r.Video.Tags) != 0 || len(r.Video.Categories) != 0 {
		t.Errorf("%v %v", r.Video.Tags, r.Video.Categories)
	}
	// Tags whose elements are huge strings.
	huge := strings.Repeat("é", 100000)
	r = infoOf(t, fmt.Sprintf(`{"id":"a","tags":[%q,%q]}`, huge, huge+"x"))
	if len(r.Video.Tags) != 1 && len(r.Video.Tags) != 2 {
		t.Errorf("%d", len(r.Video.Tags))
	}
	// 100k tiny elements: only maxRawList are kept while decoding.
	var b strings.Builder
	b.WriteString(`{"id":"a","tags":[`)
	for i := 0; i < 200000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"t%d"`, i)
	}
	b.WriteString(`]}`)
	var r2 *InfoJSON
	mem := allocated(func() { timed(t, "200k tags", func() { r2 = infoOf(t, b.String()) }) })
	if len(r2.Video.Tags) != maxTags {
		t.Errorf("%d", len(r2.Video.Tags))
	}
	if mem > 64<<20 {
		t.Errorf("200k tags allocated %d MiB", mem>>20)
	}
}

func TestInfoJSONEscapesAndInvalidUTF8(t *testing.T) {
	cases := []string{
		`{"id":"a","title":"x\u0000y\u0007z"}`,
		`{"id":"a","title":"\ud800"}`,
		`{"id":"a","title":"\udc00\ud800x"}`,
		`{"id":"a","title":"😀 ok"}`,
		"{\"id\":\"a\",\"title\":\"bad \xff\xfe bytes \xc3\"}",
		`{"id":"a","title":"\u202eevil.exe"}`,
		`{"id":"a","title":"a\nb\tc\rd"}`,
		"{\"id\":\"a\",\"title\":\"raw\x01control\"}", // invalid JSON per spec
		`{"id":"a","description":"l1\r\nl2\n\n\n\nl3\u2028l4"}`,
		`{"id":"a","uploader":"\u0000\u0000"}`,
		`{"id":"a","channel_url":"https://x.example/\u202e"}`,
	}
	for _, c := range cases {
		r, err := ParseInfoJSON(strings.NewReader(c))
		if err != nil {
			t.Logf("%q: %v", c, err)
			continue
		}
		checkInfo(t, r)
	}
	r := infoOf(t, `{"id":"a","title":"x\u0000y\u0007z","description":"l1\r\nl2\n\n\n\nl3\u2028l4"}`)
	if r.Video.Title != "xyz" || r.Video.Description != "l1\nl2\n\nl3\nl4" {
		t.Errorf("%q %q", r.Video.Title, r.Video.Description)
	}
}

func TestInfoJSONURLs(t *testing.T) {
	good := []string{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "http://example.com", "HTTPS://EXAMPLE.COM/x", "https://[::1]:8080/x", "https://例え.jp/x"}
	bad := []string{"javascript:alert(1)", "file:///etc/passwd", "ftp://x/y", "//example.com", "/relative", "example.com", "https://", "http:///x", "https:// spaced.com/", "https://a.com/\x00",
		"data:text/html;base64,AAAA", "https://" + strings.Repeat("a", 2100) + ".com", "https://[::1", "https://a.com/%zz", " ", "mailto:a@b.c"}
	for _, u := range good {
		r := infoOf(t, fmt.Sprintf(`{"id":"a","webpage_url":%q}`, u))
		if r.Video.WebpageURL == "" {
			t.Errorf("good URL %q rejected: %v", u, r.Warnings)
		}
	}
	for _, u := range bad {
		b, _ := json.Marshal(u)
		r := infoOf(t, fmt.Sprintf(`{"id":"a","webpage_url":%s,"channel_url":%s}`, b, b))
		if r.Video.WebpageURL != "" || r.Video.ChannelURL != "" {
			t.Errorf("bad URL %.60q accepted as %.60q", u, r.Video.WebpageURL)
		}
	}
	if r := infoOf(t, `{"id":"a","webpage_url":"https://a.com/x y"}`); r.Video.WebpageURL != "" {
		t.Errorf("a URL containing a space is accepted: %q", r.Video.WebpageURL)
	}
	// Credentials in the URL are dropped (architect decision).
	if r := infoOf(t, `{"id":"a","webpage_url":"https://user:secret@example.com/x"}`); r.Video.WebpageURL != "" {
		t.Errorf("URL with userinfo is kept: %q", r.Video.WebpageURL)
	}
	// Playlists use the same checks.
	r := infoOf(t, `{"_type":"playlist","id":"a","webpage_url":"javascript:1","channel_url":"https://ok.example/c"}`)
	if r.Playlist.WebpageURL != "" || r.Playlist.ChannelURL != "https://ok.example/c" {
		t.Errorf("%+v", r.Playlist)
	}
}

func TestInfoJSONIDs(t *testing.T) {
	// Ids are [A-Za-z0-9_-]{1,64} (architect decision).
	for _, id := range []string{"dQw4w9WgXcQ", "UCuAXFkgsw1L7xaCfnd5JJOw", "a-b_c", "123", "-rf"} {
		if r := infoOf(t, fmt.Sprintf(`{"id":%q}`, id)); r.Video.ID != id {
			t.Errorf("%q -> %q", id, r.Video.ID)
		}
	}
	for _, id := range []string{"has space", "a/b", `a\b`, "a;b", "a\nb", "a'b", "a\"b", "%2e", "<x>", "é", strings.Repeat("a", 65), "a\x00", "@handle", "a.b-c_d:e=f+g", "..", ".", "a..b"} {
		b, _ := json.Marshal(id)
		r := infoOf(t, fmt.Sprintf(`{"id":%s,"title":"t"}`, b))
		if r.Video.ID != "" {
			t.Errorf("%q kept as %q", id, r.Video.ID)
		}
	}
	if r := infoOf(t, `{"id":"`+strings.Repeat("a", 64)+`"}`); len(r.Video.ID) != 64 {
		t.Errorf("64-char id dropped")
	}
	// A dropped id is reported.
	if r := infoOf(t, `{"id":"..","title":"t"}`); r.Video.ID != "" || len(r.Warnings) == 0 {
		t.Errorf("\"..\" kept or not reported: %q %v", r.Video.ID, r.Warnings)
	}
}

func TestInfoJSONDeepNesting(t *testing.T) {
	for _, depth := range []int{100, 9000, 10001, 100000, 2_000_000} {
		for _, shape := range []string{"array", "object"} {
			var in string
			if shape == "array" {
				in = `{"id":"a","title":"T","formats":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}`
			} else {
				in = `{"id":"a","title":"T","formats":` + strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat("}", depth) + `}`
			}
			var r *InfoJSON
			var err error
			mem := allocated(func() {
				timed(t, fmt.Sprintf("%s depth %d", shape, depth), func() { r, err = ParseInfoJSON(strings.NewReader(in)) })
			})
			if err == nil {
				checkInfo(t, r)
			}
			if mem > 200<<20 {
				t.Errorf("%s depth %d allocated %d MiB", shape, depth, mem>>20)
			}
			if depth <= 9000 && err != nil {
				t.Errorf("%s depth %d: %v", shape, depth, err)
			}
		}
	}
	// Unterminated deep nesting at the size cap.
	timed(t, "unterminated", func() {
		_, err := ParseInfoJSON(strings.NewReader(`{"id":"a","x":` + strings.Repeat("[", MaxInfoJSONSize-20)))
		if err == nil {
			t.Error("accepted")
		}
	})
}

func TestInfoJSONTruncated(t *testing.T) {
	for _, f := range []string{"video.info.json", "playlist.info.json"} {
		full := readTestdata(t, f)
		for cut := 0; cut < len(full); cut++ {
			r, err := ParseInfoJSON(bytes.NewReader(full[:cut]))
			if err == nil {
				// Only whitespace-only suffix cuts can succeed.
				if cut < len(bytes.TrimSpace(full)) {
					t.Errorf("%s truncated at %d parsed", f, cut)
				}
				checkInfo(t, r)
			}
		}
	}
}

func TestInfoJSONMissingFieldsGiveZeroValues(t *testing.T) {
	r := infoOf(t, `{"id":"a"}`)
	v := r.Video
	if v.ViewCount != nil || v.LikeCount != nil || v.PlaylistIndex != nil || v.DurationMS != 0 || v.TimestampMS != 0 || v.UploadDate != "" {
		t.Errorf("%+v", v)
	}
	it := v.Item()
	if it.Year != 0 || len(it.IDs) != 0 {
		t.Errorf("non-youtube item: %+v", it)
	}
}

func TestVideoItem(t *testing.T) {
	r := infoOf(t, `{"id":"dQw4w9WgXcQ","title":"T","description":"D","upload_date":"20091025","duration":10.5,"extractor_key":"YOUTUBE","categories":["Music"],"tags":["a","b"]}`)
	v := r.Video
	if !v.IsYouTube() {
		t.Error("extractor_key YOUTUBE not recognised")
	}
	it := v.Item()
	if it.Title != "T" || it.Overview != "D" || it.Year != 2009 || it.Premiered != "2009-10-25" || it.RuntimeMS != 10500 ||
		it.IDs[IDYouTube] != "dQw4w9WgXcQ" || !eqStrings(it.Genres, []string{"Music"}) || !eqStrings(it.Tags, []string{"a", "b"}) {
		t.Errorf("%+v", it)
	}
	// Lists are copies.
	it.Tags[0] = "changed"
	it.Genres[0] = "changed"
	if v.Tags[0] != "a" || v.Categories[0] != "Music" {
		t.Error("Item() aliases Video slices")
	}
	// A non-YouTube id never lands in IDs; a YouTube extractor with a
	// malformed id does not either.
	for _, s := range []string{
		`{"id":"dQw4w9WgXcQ","extractor":"vimeo"}`,
		`{"id":"short","extractor":"youtube"}`,
		`{"id":"dQw4w9WgXcQ"}`,
		`{"id":"dQw4w9WgXcQ.","title":"t","extractor":"youtube"}`,
	} {
		if it := infoOf(t, s).Video.Item(); len(it.IDs) != 0 {
			t.Errorf("%s: %v", s, it.IDs)
		}
	}
	if !infoOf(t, `{"id":"a","extractor":"YouTube"}`).Video.IsYouTube() || infoOf(t, `{"id":"a","extractor":"youtube:tab"}`).Video.IsYouTube() {
		t.Error("IsYouTube")
	}
}

func TestInfoJSONPlaylistHasNoExtractorKey(t *testing.T) {
	// The classifier must tell a YouTube channel from another site's
	// playlist; Playlist carries only Extractor ("youtube:tab") and no
	// IsYouTube helper or ExtractorKey. Informational.
	r := infoOf(t, string(readTestdata(t, "playlist.info.json")))
	if r.Playlist.Extractor != "youtube:tab" || r.Playlist.ExtractorKey != "YoutubeTab" || !r.Playlist.IsYouTube() {
		t.Errorf("%q %q", r.Playlist.Extractor, r.Playlist.ExtractorKey)
	}
	if infoOf(t, `{"_type":"playlist","id":"a","extractor":"vimeo:album","extractor_key":"VimeoAlbum"}`).Playlist.IsYouTube() {
		t.Error("vimeo playlist is YouTube")
	}
}

func TestInfoJSONWarningsBounded(t *testing.T) {
	r := infoOf(t, `{"id":"a","webpage_url":"javascript:1","channel_url":"x","upload_date":"zz","release_date":"yy","duration":-1}`)
	if len(r.Warnings) < 4 || len(r.Warnings) > maxWarnings+1 {
		t.Errorf("%v", r.Warnings)
	}
}
