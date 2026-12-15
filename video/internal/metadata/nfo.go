package metadata

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// NFOKind is the kind of document an NFO file holds.
type NFOKind string

// NFO kinds. NFOURL is a file that is not XML but names an IMDb, TMDB or
// TVDB page; its single item carries only IDs.
const (
	NFOMovie   NFOKind = "movie"
	NFOShow    NFOKind = "tvshow"
	NFOEpisode NFOKind = "episode"
	NFOSeason  NFOKind = "season"
	NFOURL     NFOKind = "url"
)

// NFO is a parsed Kodi NFO file.
type NFO struct {
	Kind NFOKind
	// Items holds one item, except for an episode file covering several
	// episodes, which holds one per <episodedetails> in file order.
	Items    []Item
	Warnings []string
}

// Limits on the XML structure. Together with the run caps of nfoReader
// they keep the decoder's allocations for any input within MaxNFOSize to a
// few MiB: encoding/xml allocates per token and per open element.
const (
	maxNFODepth  = 64
	maxNFOTokens = 100_000
	// nfoTextRunCap bounds character data between two tags (and a CDATA
	// section); nfoTagRunCap bounds one tag. Bytes past a cap are dropped.
	nfoTextRunCap = 256 << 10
	nfoTagRunCap  = 8 << 10
	// nfoListRaw is the raw-text budget of one list entry ("A / B / C"
	// is split later).
	nfoListRaw = 4 << 10
)

var (
	errNFOTooDeep = fmt.Errorf("elements nested deeper than %d levels", maxNFODepth)
	errNFOTooMany = fmt.Errorf("more than %d XML tokens", maxNFOTokens)
)

// ParseNFO reads at most MaxNFOSize bytes from r and parses them.
func ParseNFO(r io.Reader) (*NFO, error) {
	b, err := readCapped(r, MaxNFOSize)
	if err != nil {
		return nil, err
	}
	return ParseNFOBytes(b)
}

var nfoRoots = map[string]NFOKind{
	"movie":          NFOMovie,
	"tvshow":         NFOShow,
	"episodedetails": NFOEpisode,
	"season":         NFOSeason,
}

// ParseNFOBytes parses a Kodi NFO file. It fails with ErrTooLarge past
// MaxNFOSize, and with ErrNoMetadata when the file holds neither a known
// root element nor a recognisable IMDb/TMDB/TVDB URL.
func ParseNFOBytes(b []byte) (*NFO, error) {
	if len(b) > MaxNFOSize {
		return nil, ErrTooLarge
	}
	w := &warnings{}
	doc := toUTF8(b, w)
	start := findNFORoot(doc)
	if start < 0 {
		return urlNFO(doc, w)
	}
	// Decoding starts at the root element: leading junk, the XML
	// declaration (whose encoding toUTF8 has applied) and any DOCTYPE with
	// its entity definitions are never seen by the decoder.
	fr := &nfoReader{src: doc, pos: start}
	d := xml.NewDecoder(fr)
	d.Strict = false
	d.Entity = xml.HTMLEntity
	// nfoReader removes every <?xml?> declaration, so this never switches
	// charsets; it is set so that a missed one cannot fail the parse.
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	p := &nfoParser{d: d, closeTo: -1}

	res := &NFO{}
	lastEnd := -1
	capped := false
	err := p.top(func(se xml.StartElement, kind NFOKind) error {
		if res.Kind != "" && (kind != res.Kind || kind != NFOEpisode) {
			w.add("ignoring extra <%s> element", se.Name.Local)
			return p.body(nil, nil)
		}
		if len(res.Items) >= maxEpisodes {
			if !capped {
				w.add("more than %d episodes; ignoring the rest", maxEpisodes)
				capped = true
			}
			return p.body(nil, nil)
		}
		x, err := p.root()
		// Past the token cap the item read so far is kept, truncated: the
		// cap stops hostile files, but a huge real one still yields data.
		if err != nil && !errors.Is(err, errNFOTooMany) {
			return fmt.Errorf("<%s>: %w", se.Name.Local, err)
		}
		res.Kind = kind
		lastEnd = fr.pos
		res.Items = append(res.Items, x.item(kind, w))
		return err
	})
	if err != nil {
		if len(res.Items) == 0 {
			return nil, fmt.Errorf("metadata: nfo: %w", err)
		}
		w.add("ignoring the rest of the file: %v", err)
	}
	if len(res.Items) == 0 {
		return urlNFO(doc, w)
	}
	// Kodi lets a URL follow the XML so its scraper knows the title; the
	// ids in it are as good as uniqueid elements, but rank below them.
	outside := idsFromText(doc[:start])
	if lastEnd >= 0 && lastEnd <= len(doc) {
		Merge(&outside, idsFromText(doc[lastEnd:]))
	}
	for k, v := range outside.IDs {
		setID(&res.Items[0], k, v)
	}
	res.Warnings = w.list
	return res, nil
}

// findNFORoot returns the offset of the first root start tag (case
// insensitive) that is not inside a comment, processing instruction,
// CDATA section or DOCTYPE, or -1. It is linear: every construct is
// skipped with one forward search, and an unterminated one ends the scan.
func findNFORoot(doc []byte) int {
	for i := 0; ; {
		j := bytes.IndexByte(doc[i:], '<')
		if j < 0 {
			return -1
		}
		i += j
		rest := doc[i:]
		var end int
		switch {
		case bytes.HasPrefix(rest, []byte("<!--")):
			end = indexAfter(rest, 4, "-->")
		case bytes.HasPrefix(rest, []byte("<?")):
			end = indexAfter(rest, 2, "?>")
		case bytes.HasPrefix(rest, []byte("<![CDATA[")):
			end = indexAfter(rest, 9, "]]>")
		case bytes.HasPrefix(rest, []byte("<!")):
			end = -1
			depth := 0
		scan:
			for k := 2; k < len(rest); k++ {
				switch rest[k] {
				case '[':
					depth++
				case ']':
					depth--
				case '>':
					if depth <= 0 {
						end = k + 1
						break scan
					}
				}
			}
		default:
			if isRootTag(rest) {
				return i
			}
			end = 1
		}
		if end < 0 {
			return -1
		}
		i += end
	}
}

// indexAfter returns the offset just past the first sep in b[from:], or -1.
func indexAfter(b []byte, from int, sep string) int {
	k := bytes.Index(b[from:], []byte(sep))
	if k < 0 {
		return -1
	}
	return from + k + len(sep)
}

// isRootTag reports whether b starts with "<name" of a root element
// followed by a space, '>' or '/'.
func isRootTag(b []byte) bool {
	for name := range nfoRoots {
		n := len(name) + 1
		if len(b) > n && bytes.EqualFold(b[1:n], []byte(name)) {
			switch b[n] {
			case ' ', '\t', '\n', '\r', '>', '/':
				return true
			}
		}
	}
	return false
}

func urlNFO(doc []byte, w *warnings) (*NFO, error) {
	it := idsFromText(doc)
	if len(it.IDs) == 0 {
		return nil, ErrNoMetadata
	}
	return &NFO{Kind: NFOURL, Items: []Item{it}, Warnings: w.list}, nil
}

var (
	reURLIMDb = regexp.MustCompile(`(?i)imdb\.[a-z.]{2,10}/(?:[a-z]{2}/)?title/(tt\d{7,10})`)
	reURLTMDb = regexp.MustCompile(`(?i)themoviedb\.org/(?:[a-z]{2}/)?(?:movie|tv)/(\d{1,12})`)
	reURLTVDb = regexp.MustCompile(`(?i)thetvdb\.com/\S*?[?&](?:id|seriesid)=(\d{1,12})|thetvdb\.com/dereferrer/series/(\d{1,12})`)
)

// idsFromText extracts external ids from site URLs in free text.
func idsFromText(b []byte) Item {
	var it Item
	if m := reURLIMDb.FindSubmatch(b); m != nil {
		setID(&it, IDIMDb, string(m[1]))
	}
	if m := reURLTMDb.FindSubmatch(b); m != nil {
		setID(&it, IDTMDb, string(m[1]))
	}
	if m := reURLTVDb.FindSubmatch(b); m != nil {
		setID(&it, IDTVDb, string(m[1])+string(m[2]))
	}
	return it
}

// nfoReader feeds the decoder from clean UTF-8 (see toUTF8), rewriting on
// the fly what would make encoding/xml fail the whole file even in
// non-strict mode, and bounding what it would buffer:
//
//   - comments and processing instructions are removed, including stray
//     <?xml?> declarations, which would otherwise switch charsets or fail
//     on an unknown encoding or version;
//   - numeric character references to characters XML forbids (&#0;,
//     &#x1F;, &#xFFFE; ...) are removed;
//   - a '<' that cannot start markup ("a < b") becomes "&lt;", and "]]>"
//     in text becomes "]]&gt;";
//   - character data runs and tags longer than their caps are truncated.
//
// It implements io.ByteReader, so the decoder reads it without a buffer.
type nfoReader struct {
	src      []byte
	pos      int
	out      []byte // pending output
	outI     int
	run      int  // source bytes in the current text run or tag
	inTag    bool // after a markup '<', before its '>'
	cdata    bool
	dropping bool // over the run cap: drop until the run ends
	brackets int  // consecutive ']' just emitted in text
}

var (
	escLT      = []byte("&lt;")
	escGT      = []byte("&gt;")
	cdataStart = []byte("<![CDATA[")
	cdataEnd   = []byte("]]>")
)

// ReadByte implements io.ByteReader.
func (r *nfoReader) ReadByte() (byte, error) {
	for r.outI >= len(r.out) {
		if r.pos >= len(r.src) {
			return 0, io.EOF
		}
		r.step()
	}
	c := r.out[r.outI]
	r.outI++
	return c, nil
}

// Read implements io.Reader.
func (r *nfoReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		c, err := r.ReadByte()
		if err != nil {
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		p[n] = c
		n++
	}
	return n, nil
}

// step consumes one unit of input at r.pos and sets r.out to its output.
func (r *nfoReader) step() {
	i, c := r.pos, r.src[r.pos]
	r.out, r.outI = nil, 0
	if r.cdata {
		if c == ']' && bytes.HasPrefix(r.src[i:], cdataEnd) {
			r.out, r.pos = cdataEnd, i+len(cdataEnd)
			r.cdata, r.run, r.dropping = false, 0, false
			return
		}
		r.text(r.src[i:i+1], nfoTextRunCap)
		return
	}
	switch c {
	case '<':
		rest := r.src[i:]
		switch {
		case bytes.HasPrefix(rest, []byte("<!--")):
			r.pos = skipPast(r.src, i+4, "-->")
			return
		case bytes.HasPrefix(rest, []byte("<?")):
			r.pos = skipPast(r.src, i+2, "?>")
			return
		case bytes.HasPrefix(rest, cdataStart):
			r.out, r.pos = cdataStart, i+len(cdataStart)
			r.cdata, r.run, r.dropping, r.brackets = true, 0, false, 0
			return
		}
		if i+1 < len(r.src) && markupStart(r.src[i+1]) {
			r.out, r.pos = r.src[i:i+1], i+1
			r.inTag, r.run, r.dropping, r.brackets = true, 0, false, 0
			return
		}
		r.textCapped(escLT)
		return
	case '>':
		if r.inTag {
			r.out, r.pos = r.src[i:i+1], i+1
			r.inTag, r.run, r.dropping = false, 0, false
			return
		}
		if r.brackets >= 2 {
			r.textCapped(escGT)
			return
		}
	case '&':
		if end, ok := forbiddenRef(r.src, i); ok {
			r.pos = end
			return
		}
	}
	r.textCapped(r.src[i : i+1])
}

func (r *nfoReader) textCapped(out []byte) {
	limit := nfoTextRunCap
	if r.inTag {
		limit = nfoTagRunCap
	}
	r.text(out, limit)
}

// text emits out for the one source byte at r.pos, unless the run is over
// limit. Dropping starts only at a rune boundary and lasts until the run
// ends, so the output stays valid UTF-8.
func (r *nfoReader) text(out []byte, limit int) {
	c := r.src[r.pos]
	r.pos++
	if !r.dropping && r.run >= limit && (c < 0x80 || c >= 0xC0) {
		r.dropping = true
	}
	if r.dropping {
		return
	}
	r.run++
	r.out = out
	if c == ']' && !r.inTag && !r.cdata {
		r.brackets++
	} else {
		r.brackets = 0
	}
}

// skipPast returns the offset just past the first sep at or after from, or
// len(b) when there is none.
func skipPast(b []byte, from int, sep string) int {
	if from > len(b) {
		return len(b)
	}
	if k := indexAfter(b, from, sep); k >= 0 {
		return k
	}
	return len(b)
}

func markupStart(c byte) bool {
	return c == '/' || c == '!' || c == '?' || c == '_' || c == ':' ||
		'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c >= 0x80
}

// forbiddenRef reports whether b[i:] starts with a numeric character
// reference, as encoding/xml reads one, to a character XML forbids, and
// returns the offset after it. References past U+10FFFF are left alone:
// the non-strict decoder keeps them as text.
func forbiddenRef(b []byte, i int) (int, bool) {
	j := i + 1
	if j >= len(b) || b[j] != '#' {
		return 0, false
	}
	j++
	base := uint64(10)
	if j < len(b) && b[j] == 'x' {
		base = 16
		j++
	}
	var v uint64
	digits := 0
	for ; j < len(b); j++ {
		var d uint64
		switch c := b[j]; {
		case '0' <= c && c <= '9':
			d = uint64(c - '0')
		case base == 16 && 'a' <= c && c <= 'f':
			d = uint64(c-'a') + 10
		case base == 16 && 'A' <= c && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			goto done
		}
		digits++
		if v <= 0x10FFFF {
			v = v*base + d
		}
	}
done:
	if digits == 0 || j >= len(b) || b[j] != ';' || v > 0x10FFFF {
		return 0, false
	}
	r := rune(v)
	inRange := r == 0x09 || r == 0x0A || r == 0x0D ||
		r >= 0x20 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000
	return j + 1, !inRange
}

// nfoParser walks the decoder's raw tokens with its own element stack,
// bounded in depth and token count. A mismatched end tag closes the open
// element it names, and the ones inside it. An end tag naming no open
// element closes the innermost element below the root, as a typo such as
// <title>x</titel> needs, and is ignored directly inside the root, so a
// stray </b> cannot end the document early.
type nfoParser struct {
	d       *xml.Decoder
	tokens  int
	stack   []string
	closeTo int // stack index closed by a mismatched end tag, or -1
	rootAt  int // stack index of the root element being read
	buf     []byte
}

func (p *nfoParser) token() (xml.Token, error) {
	if p.tokens >= maxNFOTokens {
		return nil, errNFOTooMany
	}
	p.tokens++
	return p.d.RawToken()
}

func (p *nfoParser) push(name string) error {
	if len(p.stack) >= maxNFODepth {
		return errNFOTooDeep
	}
	p.stack = append(p.stack, name)
	return nil
}

// match returns the index of the innermost open element named name.
func (p *nfoParser) match(name string) int {
	for k := len(p.stack) - 1; k >= 0; k-- {
		if strings.EqualFold(p.stack[k], name) {
			return k
		}
	}
	return -1
}

// top walks the document outside root elements, descending into unknown
// wrappers such as <xbmcmultiepisode>, and calls onRoot for each root
// start tag; onRoot must consume the root's body.
func (p *nfoParser) top(onRoot func(xml.StartElement, NFOKind) error) error {
	for {
		tok, err := p.token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := p.push(t.Name.Local); err != nil {
				return err
			}
			if kind, ok := nfoRoots[strings.ToLower(t.Name.Local)]; ok {
				p.rootAt = len(p.stack) - 1
				if err := onRoot(t, kind); err != nil {
					return err
				}
				if p.closeTo >= 0 {
					p.stack = p.stack[:p.closeTo]
					p.closeTo = -1
				}
			}
		case xml.EndElement:
			if k := p.match(t.Name.Local); k >= 0 {
				p.stack = p.stack[:k]
			}
		}
	}
}

// body consumes the content of the element on top of the stack through
// its end tag, passing direct character data to text and each child start
// tag (already pushed) to child, which must consume the child's body. A
// nil text discards data; a nil child skips children.
func (p *nfoParser) body(text func([]byte), child func(xml.StartElement) error) error {
	me := len(p.stack) - 1
	for {
		tok, err := p.token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := p.push(t.Name.Local); err != nil {
				return err
			}
			if child != nil {
				err = child(t)
			} else {
				err = p.body(nil, nil)
			}
			if err != nil {
				return err
			}
			if p.closeTo >= 0 {
				p.stack = p.stack[:me]
				if p.closeTo == me {
					p.closeTo = -1
				}
				return nil
			}
		case xml.EndElement:
			k := p.match(t.Name.Local)
			if k < 0 {
				if me <= p.rootAt {
					continue
				}
				k = me
			}
			p.stack = p.stack[:me]
			if k < me {
				p.closeTo = k
			}
			return nil
		case xml.CharData:
			if text != nil {
				text(t)
			}
		}
	}
}

// scalar reads the element's direct text, keeping at most budget bytes.
func (p *nfoParser) scalar(budget int) (string, error) {
	p.buf = p.buf[:0]
	err := p.body(func(c []byte) { p.buf = appendCapped(p.buf, c, budget) }, nil)
	return string(p.buf), err
}

// rawBudget is the raw-text budget for a field of max runes: enough for
// max four-byte runes plus whitespace that cleaning collapses.
func rawBudget(max int) int { return 8*max + 1024 }

// appendCapped appends c to b up to budget bytes, cutting at a rune start.
func appendCapped(b, c []byte, budget int) []byte {
	room := budget - len(b)
	if room <= 0 {
		return b
	}
	if len(c) > room {
		for room > 0 && c[room]&0xC0 == 0x80 {
			room--
		}
		c = c[:room]
	}
	return append(b, c...)
}

func attr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

type nfoActor struct {
	Name, Role, Order, Type string
}

type nfoRating struct {
	Name, Max, Default, Value string
}

type nfoUniqueID struct {
	Type, Default, Value string
}

// nfoXML holds the fields of all four root elements; only the ones the
// root uses are read. Scalars keep the last occurrence; lists keep at most
// maxRawList entries.
type nfoXML struct {
	Title, OriginalTitle, SortTitle, ShowTitle string
	Plot, Outline, Tagline                     string
	Year, Premiered, ReleaseDate, Aired        string
	EndDate, Runtime, MPAA, Rating             string
	Ratings                                    []nfoRating
	Genres, Studios, Tags                      []string
	Actors                                     []nfoActor
	Directors, Credits, Writers                []string
	Creators, Producers                        []string
	UniqueIDs                                  []nfoUniqueID
	ID, IMDbID, TMDbID, TVDbID                 string
	Season, Episode, SeasonNumber              string
	SetName, SetText                           string
	Status                                     string
}

// root reads the body of a root element.
func (p *nfoParser) root() (*nfoXML, error) {
	x := &nfoXML{}
	scalars := map[string]struct {
		dst *string
		max int
	}{
		"title": {&x.Title, maxTitle}, "originaltitle": {&x.OriginalTitle, maxTitle},
		"sorttitle": {&x.SortTitle, maxTitle}, "showtitle": {&x.ShowTitle, maxTitle},
		"plot": {&x.Plot, maxOverview}, "outline": {&x.Outline, maxOverview}, "tagline": {&x.Tagline, maxTagline},
		"year": {&x.Year, 40}, "premiered": {&x.Premiered, 40}, "releasedate": {&x.ReleaseDate, 40},
		"aired": {&x.Aired, 40}, "enddate": {&x.EndDate, 40}, "runtime": {&x.Runtime, 40},
		"mpaa": {&x.MPAA, maxShort}, "rating": {&x.Rating, 40}, "id": {&x.ID, maxID},
		"imdbid": {&x.IMDbID, maxID}, "tmdbid": {&x.TMDbID, maxID}, "tvdbid": {&x.TVDbID, maxID},
		"season": {&x.Season, 40}, "episode": {&x.Episode, 40}, "seasonnumber": {&x.SeasonNumber, 40},
		"status": {&x.Status, maxShort},
	}
	lists := map[string]*[]string{
		"genre": &x.Genres, "studio": &x.Studios, "tag": &x.Tags, "director": &x.Directors,
		"credits": &x.Credits, "writer": &x.Writers, "creator": &x.Creators, "producer": &x.Producers,
	}
	err := p.body(nil, func(se xml.StartElement) error {
		name := se.Name.Local
		if f, ok := scalars[name]; ok {
			v, err := p.scalar(rawBudget(f.max))
			*f.dst = v
			return err
		}
		if l, ok := lists[name]; ok {
			if len(*l) >= maxRawList {
				return p.body(nil, nil)
			}
			v, err := p.scalar(nfoListRaw)
			*l = append(*l, v)
			return err
		}
		switch name {
		case "actor":
			return p.actor(x)
		case "ratings":
			return p.body(nil, func(se xml.StartElement) error {
				if se.Name.Local != "rating" || len(x.Ratings) >= maxRawList {
					return p.body(nil, nil)
				}
				r := nfoRating{Name: attr(se, "name"), Max: attr(se, "max"), Default: attr(se, "default")}
				err := p.body(nil, func(se xml.StartElement) error {
					if se.Name.Local != "value" {
						return p.body(nil, nil)
					}
					v, err := p.scalar(rawBudget(40))
					r.Value = v
					return err
				})
				x.Ratings = append(x.Ratings, r)
				return err
			})
		case "uniqueid":
			if len(x.UniqueIDs) >= maxRawList {
				return p.body(nil, nil)
			}
			v, err := p.scalar(rawBudget(maxID))
			x.UniqueIDs = append(x.UniqueIDs, nfoUniqueID{Type: attr(se, "type"), Default: attr(se, "default"), Value: v})
			return err
		case "set":
			// Both <set>Name</set> and <set><name>Name</name></set>.
			var text []byte
			err := p.body(func(c []byte) { text = appendCapped(text, c, rawBudget(maxTitle)) }, func(se xml.StartElement) error {
				if se.Name.Local != "name" {
					return p.body(nil, nil)
				}
				v, err := p.scalar(rawBudget(maxTitle))
				x.SetName = v
				return err
			})
			x.SetText = string(text)
			return err
		}
		return p.body(nil, nil)
	})
	return x, err
}

func (p *nfoParser) actor(x *nfoXML) error {
	if len(x.Actors) >= maxRawList {
		return p.body(nil, nil)
	}
	var a nfoActor
	err := p.body(nil, func(se xml.StartElement) error {
		var dst *string
		switch se.Name.Local {
		case "name":
			dst = &a.Name
		case "role":
			dst = &a.Role
		case "order":
			dst = &a.Order
		case "type":
			dst = &a.Type
		default:
			return p.body(nil, nil)
		}
		v, err := p.scalar(rawBudget(maxName))
		*dst = v
		return err
	})
	x.Actors = append(x.Actors, a)
	return err
}

func (x *nfoXML) item(kind NFOKind, w *warnings) Item {
	it := Item{
		Title:          cleanLine(x.Title, maxTitle),
		OriginalTitle:  cleanLine(x.OriginalTitle, maxTitle),
		SortTitle:      cleanLine(x.SortTitle, maxTitle),
		ShowTitle:      cleanLine(x.ShowTitle, maxTitle),
		Overview:       cleanText(x.Plot, maxOverview),
		Tagline:        cleanLine(x.Tagline, maxTagline),
		OfficialRating: cleanLine(strings.TrimPrefix(strings.TrimSpace(x.MPAA), "Rated "), maxShort),
		Status:         cleanLine(x.Status, maxShort),
		Set:            cleanLine(x.SetName, maxTitle),
	}
	if it.Overview == "" {
		it.Overview = cleanText(x.Outline, maxOverview)
	}
	if it.Set == "" {
		it.Set = cleanLine(x.SetText, maxTitle)
	}

	if s := strings.TrimSpace(x.Year); s != "" {
		if y, ok := leadingInt(s); ok && validYear(y) {
			it.Year = y
		} else {
			w.add("ignoring year %q", cleanLine(s, 40))
		}
	}
	for _, s := range []string{x.Premiered, x.ReleaseDate, x.Aired} {
		if strings.TrimSpace(s) == "" {
			continue
		}
		date, y, ok := parseDate(s)
		if !ok {
			w.add("ignoring date %q", cleanLine(s, 40))
			continue
		}
		if it.Year == 0 {
			it.Year = y
		}
		if date != "" {
			it.Premiered = date
			break
		}
	}
	// One item never carries a year that contradicts its date: Kodi itself
	// derives the year from <premiered> since v19.
	if it.Premiered != "" {
		if py := atoi(it.Premiered[:4]); it.Year != py {
			if it.Year != 0 {
				w.add("year %d contradicts date %s; using %d", it.Year, it.Premiered, py)
			}
			it.Year = py
		}
	}
	if kind == NFOShow && strings.TrimSpace(x.EndDate) != "" {
		if date, _, ok := parseDate(x.EndDate); ok && date != "" {
			it.Ended = date
		} else {
			w.add("ignoring end date %q", cleanLine(x.EndDate, 40))
		}
	}
	if s := strings.TrimSpace(x.Runtime); s != "" {
		if m, ok := parseRuntime(s); ok {
			it.RuntimeMS = int64(m) * 60_000
		} else {
			w.add("ignoring runtime %q", cleanLine(s, 40))
		}
	}
	it.CommunityRating = x.communityRating(w)

	it.Genres = splitList(x.Genres, []string{"/", "|", ","}, maxShort, maxGenres)
	it.Studios = splitList(x.Studios, []string{" / "}, maxShort, maxStudios)
	it.Tags = splitList(x.Tags, nil, maxShort, maxTags)
	it.People = x.people(kind)
	x.ids(&it, kind, w)

	switch kind {
	case NFOEpisode:
		it.Season = nfoNumber(x.Season, "season", w)
		it.Episode = nfoNumber(x.Episode, "episode", w)
	case NFOSeason:
		it.Season = nfoNumber(x.SeasonNumber, "season", w)
		if it.Season == nil {
			it.Season = nfoNumber(x.Season, "season", w)
		}
	}
	return it
}

// nfoNumber parses a season or episode number. Kodi writes -1 for unknown.
func nfoNumber(s, what string, w *warnings) *int {
	s = strings.TrimSpace(s)
	if s == "" || s == "-1" {
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 100000 {
		w.add("ignoring %s number %q", what, cleanLine(s, 40))
		return nil
	}
	return intPtr(n)
}

// communityRating prefers the default entry of <ratings>, then its first
// entry, then the legacy <rating>; values are scaled to 0–10 by max.
func (x *nfoXML) communityRating(w *warnings) float64 {
	cands := make([]nfoRating, 0, len(x.Ratings)+1)
	for pass := 0; pass < 2; pass++ {
		for _, r := range x.Ratings {
			if strings.EqualFold(strings.TrimSpace(r.Default), "true") == (pass == 0) {
				cands = append(cands, r)
			}
		}
	}
	cands = append(cands, nfoRating{Value: x.Rating})
	for _, r := range cands {
		if strings.TrimSpace(r.Value) == "" {
			continue
		}
		v, ok := parseRating(r.Value)
		if max, mok := parseRating(r.Max); ok && mok && max > 0 {
			v = v * 10 / max
		}
		if !ok || v > 10 {
			w.add("ignoring rating %q", cleanLine(r.Value, 40))
			continue
		}
		if v > 0 {
			return float64(int(v*10+0.5)) / 10
		}
	}
	return 0
}

// isGuestType reports the <type> value Jellyfin and Emby write for guest
// stars. Kodi has no such marker.
func isGuestType(t string) bool {
	return strings.EqualFold(strings.TrimSpace(t), "GuestStar")
}

// people lists actors (and, in episodes, marked guest stars) then crew.
// The two groups are capped separately, so a long cast never crowds out
// the directors. An actor is de-duplicated by name and character, so one
// person playing two parts keeps both credits.
func (x *nfoXML) people(kind NFOKind) []Person {
	var out []Person
	seen := map[string]bool{}
	actors := 0
	for i, a := range x.Actors {
		if actors >= maxActors {
			break
		}
		name := cleanLine(a.Name, maxName)
		character := cleanLine(a.Role, maxName)
		role := RoleActor
		if kind == NFOEpisode && isGuestType(a.Type) {
			role = RoleGuest
		}
		key := string(role) + "\x00" + strings.ToLower(name) + "\x00" + strings.ToLower(character)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		order := i
		if n, err := strconv.Atoi(strings.TrimSpace(a.Order)); err == nil && n >= 0 && n < 100000 {
			order = n
		}
		out = append(out, Person{Name: name, Role: role, Character: character, Order: order})
		actors++
	}
	crew := 0
	for _, c := range []struct {
		names []string
		role  Role
	}{
		{x.Directors, RoleDirector},
		{append(append([]string(nil), x.Credits...), x.Writers...), RoleWriter},
		{x.Creators, RoleCreator},
		{x.Producers, RoleProducer},
	} {
		for i, n := range splitList(c.names, []string{" / "}, maxName, maxCrew) {
			key := string(c.role) + "\x00" + strings.ToLower(n)
			if crew >= maxCrew || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Person{Name: n, Role: c.role, Order: i})
			crew++
		}
	}
	return out
}

func (x *nfoXML) ids(it *Item, kind NFOKind, w *warnings) {
	keys := map[string]string{"imdb": IDIMDb, "tmdb": IDTMDb, "themoviedb": IDTMDb, "tvdb": IDTVDb, "thetvdb": IDTVDb}
	// Default uniqueids first, so they win over others of the same type.
	for pass := 0; pass < 2; pass++ {
		for _, u := range x.UniqueIDs {
			isDefault := strings.EqualFold(strings.TrimSpace(u.Default), "true")
			if isDefault != (pass == 0) {
				continue
			}
			key, ok := keys[strings.ToLower(strings.TrimSpace(u.Type))]
			if !ok {
				continue
			}
			if !setID(it, key, u.Value) {
				w.add("ignoring malformed %s id %q", key, cleanLine(u.Value, 40))
			}
		}
	}
	setID(it, IDIMDb, x.IMDbID)
	setID(it, IDTMDb, x.TMDbID)
	setID(it, IDTVDb, x.TVDbID)
	if id := strings.TrimSpace(x.ID); id != "" {
		switch {
		case setID(it, IDIMDb, id):
		case kind != NFOMovie && setID(it, IDTVDb, id):
			// Kodi's TV scrapers wrote the TVDB id into <id>.
		default:
			w.add("ignoring ambiguous <id> %q", cleanLine(id, 40))
		}
	}
}
