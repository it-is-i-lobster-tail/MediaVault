package ctl

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

type pager struct {
	limit int
	all   bool
}

func pageFlags(fs *flag.FlagSet) *pager {
	p := &pager{}
	fs.IntVar(&p.limit, "limit", 0, "page size (server default when 0)")
	fs.BoolVar(&p.all, "all", false, "follow next_cursor to the end")
	return p
}

func (p *pager) limitPtr() *int32 {
	if p.limit <= 0 {
		return nil
	}
	l := int32(p.limit)
	return &l
}

// fetchFn requests one page of a list; it returns a generated response.
type fetchFn func(cur *string) (any, error)

// pageOf checks a page response and takes out its items and next cursor.
// Every generated page response has JSON200 *XPage{Items, NextCursor}.
func pageOf[T any](resp any, err error) ([]T, *string, error) {
	if err := check(resp, err); err != nil {
		return nil, nil, err
	}
	j := reflect.ValueOf(resp).Elem().FieldByName("JSON200")
	if !j.IsValid() || j.IsNil() {
		return nil, nil, fmt.Errorf("unexpected status %d for a list", reflect.ValueOf(resp).Elem().FieldByName("HTTPResponse").Interface().(*http.Response).StatusCode)
	}
	items, _ := j.Elem().FieldByName("Items").Interface().([]T)
	next, _ := j.Elem().FieldByName("NextCursor").Interface().(*string)
	return items, next, nil
}

// maxListPages bounds how many pages one listing follows: a server that
// always names another cursor must not keep a command going for ever.
const maxListPages = 10_000

// walk calls each for every page until each returns false or the list ends.
func walk[T any](fetch fetchFn, each func(resp any, items []T, last bool) bool) error {
	var cur *string
	seen := map[string]bool{}
	for pages := 0; ; pages++ {
		if pages >= maxListPages {
			return fmt.Errorf("the listing still had more after %d pages; stopped", maxListPages)
		}
		resp, err := fetch(cur)
		items, next, err := pageOf[T](resp, err)
		if err != nil {
			return err
		}
		if !each(resp, items, next == nil) || next == nil {
			return nil
		}
		if seen[*next] {
			return fmt.Errorf("server returned the cursor %q twice", *next)
		}
		seen[*next] = true
		cur = next
	}
}

// listAll fetches one page, or every page with --all, and prints it. With
// --json and --all the pages are merged into one {items, next_cursor: null}.
func listAll[T any](c *cmdCtx, pg *pager, fetch fetchFn, text func([]T)) error {
	var all []T
	raw := []json.RawMessage{}
	var decodeErr error
	err := walk(fetch, func(resp any, items []T, last bool) bool {
		if !pg.all {
			if c.g.json {
				c.printJSON(rawBody(resp))
				return false
			}
			text(items)
			if !last {
				fmt.Fprintln(c.env.Stderr, "(more; use --all)")
			}
			return false
		}
		all = append(all, items...)
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		decodeErr = json.Unmarshal(rawBody(resp), &page)
		raw = append(raw, page.Items...)
		return decodeErr == nil
	})
	if err != nil || decodeErr != nil || !pg.all {
		return errors.Join(err, decodeErr)
	}
	if c.g.json {
		return c.printValue(map[string]any{"items": raw, "next_cursor": nil})
	}
	text(all)
	return nil
}

// collect follows every page of a list.
func collect[T any](fetch fetchFn) ([]T, error) {
	var all []T
	err := walk(fetch, func(_ any, items []T, _ bool) bool {
		all = append(all, items...)
		return true
	})
	return all, err
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// resolve turns ID|NAME into an ID: exact, case-insensitive name match
// among what the caller lists. It never guesses: names are unique only per
// owner, so two matches are an error naming each by label (its id when
// label is nil).
func resolve[T any](what, s string, list func() ([]T, error), name, id, label func(T) string) (string, error) {
	if label == nil {
		label = id
	}
	if uuidRE.MatchString(s) {
		return s, nil
	}
	items, err := list()
	if err != nil {
		return "", fmt.Errorf("resolve %s %q: %w", what, s, err)
	}
	var found []string
	for _, it := range items {
		if strings.EqualFold(name(it), s) {
			found = append(found, label(it))
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no %s named %q", what, s)
	case 1:
		for _, it := range items {
			if strings.EqualFold(name(it), s) {
				return id(it), nil
			}
		}
	}
	return "", fmt.Errorf("%d %ss are named %q; use an ID (%s)", len(found), what, s, strings.Join(found, ", "))
}

func resolveLibrary(c *cmdCtx, cl *apigen.ClientWithResponses, s string) (string, error) {
	return resolve("library", s, func() ([]apigen.Library, error) {
		return collect[apigen.Library](func(cur *string) (any, error) {
			return cl.ListLibrariesWithResponse(c.ctx, &apigen.ListLibrariesParams{Cursor: cur})
		})
	}, func(l apigen.Library) string { return l.Name }, func(l apigen.Library) string { return l.ID }, nil)
}

func listGenres(c *cmdCtx, cl *apigen.ClientWithResponses) ([]apigen.Genre, error) {
	return collect[apigen.Genre](func(cur *string) (any, error) {
		return cl.ListGenresWithResponse(c.ctx, &apigen.ListGenresParams{Cursor: cur})
	})
}

func listStudios(c *cmdCtx, cl *apigen.ClientWithResponses) ([]apigen.Studio, error) {
	return collect[apigen.Studio](func(cur *string) (any, error) {
		return cl.ListStudiosWithResponse(c.ctx, &apigen.ListStudiosParams{Cursor: cur})
	})
}

func listPeople(c *cmdCtx, cl *apigen.ClientWithResponses, q *string) ([]apigen.Person, error) {
	return collect[apigen.Person](func(cur *string) (any, error) {
		return cl.ListPeopleWithResponse(c.ctx, &apigen.ListPeopleParams{Q: q, Cursor: cur})
	})
}

func itemTitle(it apigen.ItemSummary) string {
	t := it.Title
	if it.Kind == apigen.Episode && it.SeasonNumber != nil && it.IndexNumber != nil {
		t = fmt.Sprintf("S%02dE%02d %s", *it.SeasonNumber, *it.IndexNumber, t)
	} else if it.Kind == apigen.Season && it.IndexNumber != nil && it.Title == "" {
		t = fmt.Sprintf("Season %d", *it.IndexNumber)
	}
	if it.SeriesTitle != nil && it.Kind == apigen.Episode {
		t = *it.SeriesTitle + " " + t
	}
	return t
}

func itemRows(items []apigen.ItemSummary) [][]string {
	var rows [][]string
	for _, it := range items {
		flags := ""
		if it.UserData.Played {
			flags += "P"
		}
		if it.UserData.Favourite {
			flags += "F"
		}
		rows = append(rows, []string{it.ID, string(it.Kind), itemTitle(it), str(it.Year), flags})
	}
	return rows
}

func (c *cmdCtx) items(items []apigen.ItemSummary) {
	c.table([]string{"ID", "KIND", "TITLE", "YEAR", "FLAGS"}, itemRows(items))
}

func cmdHome(c *cmdCtx, args []string) error {
	_, cl, err := c.start(c.flags("home"), args, 0, 0)
	if err != nil {
		return err
	}
	r, err := cl.GetHomeWithResponse(c.ctx)
	return c.emit(r, err, func() {
		h := r.JSON200
		section := func(name string, items []apigen.ItemSummary) {
			if len(items) > 0 {
				fmt.Fprintf(c.env.Stdout, "== %s\n", name)
				c.items(items)
			}
		}
		section("Continue watching", h.ContinueWatching)
		section("Next up", h.NextUp)
		section("Favourites", h.Favourites)
		for _, row := range h.Latest {
			section("Latest in "+row.Library.Name, row.Items)
		}
	})
}

func cmdLibraries(c *cmdCtx, args []string) error {
	fs := c.flags("libraries")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListLibrariesWithResponse(c.ctx, &apigen.ListLibrariesParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(ls []apigen.Library) {
		var rows [][]string
		for _, l := range ls {
			rows = append(rows, []string{l.ID, l.Name, string(l.Kind)})
		}
		c.table([]string{"ID", "NAME", "KIND"}, rows)
	})
}

func cmdItems(c *cmdCtx, args []string) error {
	fs := c.flags("items")
	pg := pageFlags(fs)
	var kinds multiFlag
	fs.Var(&kinds, "kind", "item kind (repeatable)")
	lib := fs.String("library", "", "library ID or name")
	parent := fs.String("parent", "", "parent item ID")
	genre := fs.String("genre", "", "genre ID or name")
	studio := fs.String("studio", "", "studio ID or name")
	person := fs.String("person", "", "person ID or name")
	year := fs.Int("year", 0, "release year")
	played := fs.Bool("played", false, "only played")
	unplayed := fs.Bool("unplayed", false, "only unplayed")
	fav := fs.Bool("favourite", false, "only favourites")
	sortBy := fs.String("sort", "", "title|added|year|premiered|rating")
	desc := fs.Bool("desc", false, "descending")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *played && *unplayed {
		return usagef("--played and --unplayed exclude each other")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	p := apigen.ListItemsParams{Limit: pg.limitPtr()}
	if *lib != "" {
		id, err := resolveLibrary(c, cl, *lib)
		if err != nil {
			return err
		}
		p.LibraryID = &id
	}
	if len(kinds) > 0 {
		ks := make([]apigen.ItemKind, len(kinds))
		for i, k := range kinds {
			ks[i] = apigen.ItemKind(k)
			if !ks[i].Valid() {
				return usagef("unknown kind %q", k)
			}
		}
		p.Kind = &ks
	}
	if *parent != "" {
		p.ParentID = parent
	}
	if *genre != "" {
		id, err := resolve("genre", *genre, func() ([]apigen.Genre, error) { return listGenres(c, cl) },
			func(g apigen.Genre) string { return g.Name }, func(g apigen.Genre) string { return g.ID }, nil)
		if err != nil {
			return err
		}
		p.GenreID = &id
	}
	if *studio != "" {
		id, err := resolve("studio", *studio, func() ([]apigen.Studio, error) { return listStudios(c, cl) },
			func(g apigen.Studio) string { return g.Name }, func(g apigen.Studio) string { return g.ID }, nil)
		if err != nil {
			return err
		}
		p.StudioID = &id
	}
	if *person != "" {
		id, err := resolve("person", *person, func() ([]apigen.Person, error) { return listPeople(c, cl, person) },
			func(g apigen.Person) string { return g.Name }, func(g apigen.Person) string { return g.ID }, nil)
		if err != nil {
			return err
		}
		p.PersonID = &id
	}
	if *year != 0 {
		y := int32(*year)
		p.Year = &y
	}
	if *played || *unplayed {
		v := *played
		p.Played = &v
	}
	if *fav {
		p.Favourite = fav
	}
	if *sortBy != "" {
		s := apigen.ItemSort(*sortBy)
		if !s.Valid() {
			return usagef("unknown sort %q", *sortBy)
		}
		p.Sort = &s
	}
	if *desc {
		o := apigen.Desc
		p.Order = &o
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		q := p
		q.Cursor = cur
		return cl.ListItemsWithResponse(c.ctx, &q)
	}, c.items)
}

func cmdItem(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("item"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.GetItemWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { c.itemDetail(r.JSON200) })
}

func names(refs []apigen.NamedRef) string {
	var s []string
	for _, r := range refs {
		s = append(s, r.Name)
	}
	return strings.Join(s, ", ")
}

func dur(ms *int64) string {
	if ms == nil {
		return ""
	}
	m := *ms / 60000
	return fmt.Sprintf("%dh%02dm", m/60, m%60)
}

func (c *cmdCtx) itemDetail(d *apigen.ItemDetail) {
	w := c.env.Stdout
	idx := ""
	if d.SeasonNumber != nil || d.IndexNumber != nil {
		idx = fmt.Sprintf("season %s index %s", str(d.SeasonNumber), str(d.IndexNumber))
	}
	c.kv("id", d.ID, "kind", string(d.Kind), "title", d.Title, "original title", str(d.OriginalTitle),
		"series", str(d.SeriesTitle), "number", idx, "year", str(d.Year), "premiered", str(d.Premiered),
		"runtime", dur(d.RuntimeMs), "rating", str(d.OfficialRating), "score", str(d.CommunityRating),
		"genres", names(d.Genres), "studios", names(d.Studios), "played", fmt.Sprint(d.UserData.Played),
		"favourite", fmt.Sprint(d.UserData.Favourite), "added", ms(d.AddedAt), "tagline", str(d.Tagline))
	if d.Overview != nil {
		fmt.Fprintf(w, "\n%s\n", *d.Overview)
	}
	if len(d.People) > 0 {
		fmt.Fprintln(w, "\n== People")
		var rows [][]string
		for _, p := range d.People {
			rows = append(rows, []string{p.PersonID, p.Name, string(p.Role), str(p.Character)})
		}
		c.table(nil, rows)
	}
	for _, v := range d.Versions {
		name := v.Name
		if name == "" {
			name = "default"
		}
		fmt.Fprintf(w, "\n== Version %s  %s  %s  %d bytes  %d part(s)", name, str(v.Container), dur(v.DurationMs), v.Size, len(v.Parts))
		if v.Missing {
			fmt.Fprint(w, "  MISSING")
		}
		fmt.Fprintln(w)
		var rows [][]string
		for _, s := range v.VideoStreams {
			rows = append(rows, []string{"video", strconv.Itoa(int(s.Index)), s.Codec, fmt.Sprintf("%dx%d", s.Width, s.Height), str(s.VideoRange)})
		}
		for _, s := range v.AudioStreams {
			rows = append(rows, []string{"audio", strconv.Itoa(int(s.Index)), s.Codec, str(s.Language), fmt.Sprintf("%dch", s.Channels)})
		}
		for _, s := range v.SubtitleStreams {
			extra := string(s.Source)
			if s.Forced {
				extra += " forced"
			}
			if s.SDH {
				extra += " sdh"
			}
			rows = append(rows, []string{"subtitle", s.ID, s.Codec, str(s.Language), extra})
		}
		c.table(nil, rows)
	}
	if d.Seasons != nil && len(*d.Seasons) > 0 {
		fmt.Fprintln(w, "\n== Seasons")
		c.items(*d.Seasons)
	}
	if len(d.Extras) > 0 {
		fmt.Fprintln(w, "\n== Extras")
		c.items(d.Extras)
	}
}

func cmdChildren(c *cmdCtx, args []string) error {
	fs := c.flags("children")
	pg := pageFlags(fs)
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListItemChildrenWithResponse(c.ctx, pos[0], &apigen.ListItemChildrenParams{Cursor: cur, Limit: pg.limitPtr()})
	}, c.items)
}

func cmdEpisodes(c *cmdCtx, args []string) error {
	fs := c.flags("episodes")
	pg := pageFlags(fs)
	season := fs.Int("season", -1, "only this season number")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	var sn *int32
	if *season >= 0 {
		v := int32(*season)
		sn = &v
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListSeriesEpisodesWithResponse(c.ctx, pos[0], &apigen.ListSeriesEpisodesParams{SeasonNumber: sn, Cursor: cur, Limit: pg.limitPtr()})
	}, c.items)
}

func cmdPeople(c *cmdCtx, args []string) error {
	fs := c.flags("people")
	pg := pageFlags(fs)
	q := fs.String("q", "", "name prefix")
	lib := fs.String("library", "", "library ID or name")
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	p := apigen.ListPeopleParams{Limit: pg.limitPtr()}
	if *q != "" {
		p.Q = q
	}
	if *lib != "" {
		id, err := resolveLibrary(c, cl, *lib)
		if err != nil {
			return err
		}
		p.LibraryID = &id
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		q := p
		q.Cursor = cur
		return cl.ListPeopleWithResponse(c.ctx, &q)
	}, c.people)
}

func (c *cmdCtx) people(ps []apigen.Person) {
	var rows [][]string
	for _, p := range ps {
		rows = append(rows, []string{p.ID, p.Name})
	}
	c.table([]string{"ID", "NAME"}, rows)
}

func cmdPerson(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("person"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.GetPersonWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() {
		p := r.JSON200
		photo := ""
		if p.Photo != nil {
			photo = p.Photo.ID
		}
		c.kv("id", p.ID, "name", p.Name, "sort name", p.SortName, "photo", photo)
	})
}

func cmdGenres(c *cmdCtx, args []string) error {
	fs := c.flags("genres")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListGenresWithResponse(c.ctx, &apigen.ListGenresParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(gs []apigen.Genre) {
		var rows [][]string
		for _, g := range gs {
			rows = append(rows, []string{g.ID, g.Name, strconv.Itoa(int(g.ItemCount))})
		}
		c.table([]string{"ID", "NAME", "ITEMS"}, rows)
	})
}

func cmdStudios(c *cmdCtx, args []string) error {
	fs := c.flags("studios")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListStudiosWithResponse(c.ctx, &apigen.ListStudiosParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(gs []apigen.Studio) {
		var rows [][]string
		for _, g := range gs {
			rows = append(rows, []string{g.ID, g.Name, strconv.Itoa(int(g.ItemCount))})
		}
		c.table([]string{"ID", "NAME", "ITEMS"}, rows)
	})
}

func cmdSearch(c *cmdCtx, args []string) error {
	fs := c.flags("search")
	limit := fs.Int("limit", 0, "results per group")
	pos, cl, err := c.start(fs, args, 1, -1)
	if err != nil {
		return err
	}
	p := apigen.SearchParams{Q: strings.Join(pos, " ")}
	if *limit > 0 {
		l := int32(*limit)
		p.Limit = &l
	}
	r, err := cl.SearchWithResponse(c.ctx, &p)
	return c.emit(r, err, func() {
		c.items(r.JSON200.Items)
		if len(r.JSON200.People) > 0 {
			fmt.Fprintln(c.env.Stdout, "\n== People")
			c.people(r.JSON200.People)
		}
	})
}

func cmdArtwork(c *cmdCtx, args []string) error {
	fs := c.flags("artwork")
	out := fs.String("o", "", "output file (required)")
	inm := fs.String("if-none-match", "", "ETag from an earlier download")
	pos, err := parse(fs, args, 2, 2)
	if err != nil {
		return err
	}
	size := apigen.ArtworkSize(pos[1])
	if !size.Valid() {
		return usagef("size must be small, medium or large")
	}
	if *out == "" {
		return usagef("artwork: -o FILE is required")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	p := apigen.GetArtworkParams{}
	if *inm != "" {
		p.IfNoneMatch = inm
	}
	r, err := cl.GetArtworkWithResponse(c.ctx, pos[0], size, &p)
	if err != nil {
		return err
	}
	if r.StatusCode() != 304 {
		if err := check(r, nil); err != nil {
			return err
		}
	}
	status := r.StatusCode()
	etag := r.HTTPResponse.Header.Get("ETag")
	if status == 200 {
		if err := os.WriteFile(*out, r.Body, 0o644); err != nil {
			return err
		}
	}
	if c.g.json {
		return c.printValue(map[string]any{"status": status, "etag": etag, "bytes": len(r.Body), "file": *out})
	}
	if status == 304 {
		fmt.Fprintf(c.env.Stdout, "not modified (etag %s)\n", etag)
	} else {
		fmt.Fprintf(c.env.Stdout, "wrote %d bytes to %s (etag %s)\n", len(r.Body), *out, etag)
	}
	return nil
}

func userData(op string) func(c *cmdCtx, args []string) error {
	return func(c *cmdCtx, args []string) error {
		fs := c.flags(op)
		at := fs.Int64("at", -1, "when the change happened (unix ms), for a change made offline; played and unplayed only")
		pos, cl, err := c.start(fs, args, 1, 1)
		if err != nil {
			return err
		}
		body := apigen.PlayedRequest{}
		if *at >= 0 {
			if op != "played" && op != "unplayed" {
				return usagef("--at applies to played and unplayed only")
			}
			body.At = at
		}
		var resp any
		var ud func() *apigen.UserData
		switch op {
		case "played":
			r, e := cl.MarkPlayedWithResponse(c.ctx, pos[0], body)
			resp, err, ud = r, e, func() *apigen.UserData { return r.JSON200 }
		case "unplayed":
			r, e := cl.MarkUnplayedWithResponse(c.ctx, pos[0], body)
			resp, err, ud = r, e, func() *apigen.UserData { return r.JSON200 }
		case "favourite":
			r, e := cl.AddFavouriteWithResponse(c.ctx, pos[0])
			resp, err, ud = r, e, func() *apigen.UserData { return r.JSON200 }
		default:
			r, e := cl.RemoveFavouriteWithResponse(c.ctx, pos[0])
			resp, err, ud = r, e, func() *apigen.UserData { return r.JSON200 }
		}
		if err != nil {
			return err
		}
		return c.emit(resp, nil, func() {
			u := ud()
			c.kv("played", fmt.Sprint(u.Played), "play count", fmt.Sprint(u.PlayCount), "favourite", fmt.Sprint(u.Favourite))
		})
	}
}
