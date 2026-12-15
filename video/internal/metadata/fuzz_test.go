package metadata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func seedFiles(f *testing.F, pattern string) {
	f.Helper()
	files, err := filepath.Glob(filepath.Join("testdata", pattern))
	if err != nil || len(files) == 0 {
		f.Fatalf("no seeds for %s", pattern)
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
}

func FuzzParseNFO(f *testing.F) {
	seedFiles(f, "*.nfo")
	for _, s := range []string{
		movieNFO, bombDoc,
		"", " ", "<movie/>", "<movie><title>x</title></movie>",
		"https://www.imdb.com/title/tt0133093/",
		"<movie><title>x</title></movie>\nhttps://www.themoviedb.org/movie/603",
		"<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><movie><title>Caf\xe9</title></movie>",
		"\xef\xbb\xbf<movie><title>bom</title></movie>",
		"<movie><title>a&#0;b</title></movie>",
		"<movie><ratings><rating max=\"100\" default=\"true\"><value>85</value></rating></ratings><runtime>1h 30m</runtime></movie>",
		"<episodedetails><season>1</season><episode>2</episode></episodedetails><episodedetails><episode>3</episode></episodedetails>",
		"<season><seasonnumber>2</seasonnumber></season>",
		"<tvshow><enddate>2013-09-29</enddate><uniqueid type=\"tvdb\" default=\"true\">81189</uniqueid></tvshow>",
		"<movie><actor><name>A</name><order>5</order></actor><director>D / E</director><genre>a/b|c,d</genre></movie>",
		"<movie><title>" + strings.Repeat("<a>", 50) + "</title></movie>",
	} {
		f.Add([]byte(s))
	}
	f.Add(utf16enc("\ufeff<movie><title>日本</title></movie>"))
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 1<<20 {
			t.Skip()
		}
		st := time.Now()
		n, err := ParseNFOBytes(in)
		if d := time.Since(st); d > slow {
			t.Fatalf("took %v", d)
		}
		if err != nil {
			if n != nil {
				t.Fatalf("result and error: %v", err)
			}
			return
		}
		checkNFO(t, n)
		// Reading from a reader gives the same answer.
		n2, err2 := ParseNFO(bytes.NewReader(in))
		if err2 != nil || !reflect.DeepEqual(n, n2) {
			t.Fatalf("reader differs: %v", err2)
		}
		// Idempotence: render each item back to NFO and parse again.
		if n.Kind == NFOURL {
			return
		}
		for i, it := range n.Items {
			if len(it.Overview) >= maxOverview-2 || strings.HasPrefix(it.OfficialRating, "Rated ") {
				continue // known cosmetic quirks, see TestCleanTextCapOverrun
			}
			n3, err := ParseNFOBytes([]byte(renderNFO(it, n.Kind)))
			if err != nil {
				t.Fatalf("item %d: re-parse of rendered item: %v", i, err)
			}
			if len(n3.Items) != 1 || !reflect.DeepEqual(n3.Items[0], it) {
				t.Fatalf("item %d not idempotent:\n first %+v\nsecond %+v\nrendered:\n%s", i, it, n3.Items, renderNFO(it, n.Kind))
			}
		}
	})
}

// infoToJSON renders the fields of a parsed video back to info.json.
func infoToJSON(v *Video) []byte {
	m := map[string]any{"id": v.ID, "title": v.Title, "description": v.Description, "upload_date": v.UploadDate,
		"uploader": v.Uploader, "uploader_id": v.UploaderID, "channel": v.Channel, "channel_id": v.ChannelID,
		"channel_url": v.ChannelURL, "webpage_url": v.WebpageURL, "extractor": v.Extractor, "extractor_key": v.ExtractorKey,
		"categories": v.Categories, "tags": v.Tags, "playlist": v.Playlist, "playlist_id": v.PlaylistID}
	if v.DurationMS != 0 {
		m["duration"] = float64(v.DurationMS) / 1000
	}
	if v.ViewCount != nil {
		m["view_count"] = *v.ViewCount
	}
	if v.LikeCount != nil {
		m["like_count"] = *v.LikeCount
	}
	if v.PlaylistIndex != nil {
		m["playlist_index"] = *v.PlaylistIndex
	}
	b, _ := json.Marshal(m)
	return b
}

func FuzzParseInfoJSON(f *testing.F) {
	seedFiles(f, "*.json")
	f.Add(bigInfo(4096))
	for _, s := range []string{
		``, `{}`, `null`, `[]`, `{"id":"a"}`, `{"id":"a","like_count":null,"view_count":null,"duration":null}`,
		`{"id":"dQw4w9WgXcQ","title":"T","upload_date":"20091025","timestamp":1256429334,"duration":212.5,"extractor":"youtube","tags":["a",1,null],"playlist_index":1}`,
		`{"_type":"playlist","id":"a","title":"P","webpage_url":"https://x.example/","entries":[{"id":"b"}]}`,
		`{"id":5,"title":[1],"tags":"x","duration":"1","view_count":{"a":1}}`,
		`{"id":"a","title":"\u0000\ud800\u202e"}`,
		`{"id":"a","webpage_url":"https://user:pw@x.example/ a"}`,
		`{"id":"a","timestamp":1e300,"duration":1e308,"view_count":1e15}`,
		"\xef\xbb\xbf{\"id\":\"a\"}",
		`{"id":"a","x":` + strings.Repeat("[", 500) + strings.Repeat("]", 500) + `}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) > 1<<20 {
			t.Skip()
		}
		st := time.Now()
		r, err := ParseInfoJSON(bytes.NewReader(in))
		if d := time.Since(st); d > slow {
			t.Fatalf("took %v", d)
		}
		if err != nil {
			if r != nil {
				t.Fatalf("result and error: %v", err)
			}
			return
		}
		checkInfo(t, r)
		if r.Kind != InfoVideo {
			return
		}
		v := r.Video
		if len(v.Description) >= maxOverview-2 {
			return
		}
		r2, err := ParseInfoJSON(bytes.NewReader(infoToJSON(v)))
		if err != nil {
			t.Fatalf("re-parse: %v\n%s", err, infoToJSON(v))
		}
		w := *v
		w.TimestampMS = 0 // not rendered
		if !reflect.DeepEqual(*r2.Video, w) {
			t.Fatalf("not idempotent:\n first %+v\nsecond %+v\njson %s", w, *r2.Video, infoToJSON(v))
		}
	})
}

// encodeTags and decodeTags give FromTags a flat string for the fuzzer:
// entries separated by \x01, key and value by the first \x00.
func encodeTags(m map[string]string) string {
	var parts []string
	for _, k := range []string{"title", "show", "date", "year", "genre", "synopsis", "description", "season_number", "episode_sort", "episode_id", "comment", "creation_time"} {
		if v, ok := m[k]; ok {
			parts = append(parts, k+"\x00"+v)
		}
	}
	return strings.Join(parts, "\x01")
}

func decodeTags(s string) map[string]string {
	m := map[string]string{}
	for _, e := range strings.Split(s, "\x01") {
		if k, v, ok := strings.Cut(e, "\x00"); ok {
			m[k] = v
		}
	}
	return m
}

func FuzzFromTags(f *testing.F) {
	for _, m := range []map[string]string{
		{"title": "Ozymandias", "show": "Breaking Bad", "season_number": "5", "episode_sort": "14", "date": "2013-09-15", "synopsis": "Long text", "genre": "Drama;Crime"},
		{"title": "Movie.Name.2010.1080p.BluRay.x264-GRP", "date": "2010"},
		{"title": "Mr. Robot.S01", "episode_id": "S01E02", "year": "2015"},
		{"title": "E.T.", "description": "short", "genre": "Sci-Fi/Fantasy, Family"},
		{"title": "x\x00y\u202e", "date": "20100715", "creation_time": "2020-01-01T00:00:00Z", "comment": "www.x.com"},
		{"date": "15/07/2010", "season_number": "-1", "episode_sort": "99999999999999999999"},
		{},
	} {
		f.Add(encodeTags(m))
	}
	f.Fuzz(func(t *testing.T, enc string) {
		if len(enc) > 1<<20 {
			t.Skip()
		}
		m := decodeTags(enc)
		it := FromTags(m)
		checkItem(t, it)
		if it.Year != 0 && it.Premiered != "" && it.Premiered[:4] != fmt.Sprintf("%04d", it.Year) {
			t.Fatalf("year %d vs premiered %s", it.Year, it.Premiered)
		}
		if len(it.Overview) >= maxOverview-2 {
			return
		}
		// Idempotence: feed the output back as tags.
		back := map[string]string{"title": it.Title, "show": it.ShowTitle, "synopsis": it.Overview, "genre": strings.Join(it.Genres, ";")}
		switch {
		case it.Premiered != "":
			back["date"] = it.Premiered
		case it.Year != 0:
			back["year"] = fmt.Sprint(it.Year)
		}
		if it.Season != nil {
			back["season_number"] = fmt.Sprint(*it.Season)
		}
		if it.Episode != nil {
			back["episode_sort"] = fmt.Sprint(*it.Episode)
		}
		again := FromTags(back)
		if !reflect.DeepEqual(it, again) {
			t.Fatalf("not idempotent:\n first %+v\nsecond %+v", it, again)
		}
	})
}
