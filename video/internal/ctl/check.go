package ctl

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// flow is one scripted end-to-end check. Later phases add flows with
// registerFlow from their own files' init functions.
type flow struct {
	help string
	run  func(k *checker, args []string) error
}

var flows = map[string]flow{}

func registerFlow(name, help string, run func(k *checker, args []string) error) {
	flows[name] = flow{help, run}
}

func init() {
	registerFlow("browse", "page, detail, artwork, filter and search over every visible library", checkBrowse)
	registerFlow("access", "non-admin gets 403 on /admin, anonymous gets 401 on every non-public route, 200 on public GETs and the uniform 404 on ticket routes; a library or share the user cannot see is 404 and its own are 200", checkAccess)
}

// checker collects PASS/FAIL results of a flow.
type checker struct {
	*cmdCtx
	cl             *apigen.ClientWithResponses
	passed, failed int
	details        map[string]*apigen.ItemDetail
}

func (k *checker) pass(format string, a ...any) {
	k.passed++
	fmt.Fprintf(k.env.Stdout, "PASS %s\n", fmt.Sprintf(format, a...))
}

func (k *checker) fail(format string, a ...any) {
	k.failed++
	fmt.Fprintf(k.env.Stdout, "FAIL %s\n", fmt.Sprintf(format, a...))
}

func cmdCheck(c *cmdCtx, args []string) error {
	if len(args) == 0 || flows[args[0]].run == nil {
		var names []string
		for n, f := range flows {
			names = append(names, n+": "+f.help)
		}
		return usagef("usage: check FLOW\n  %s", strings.Join(sortedStrings(names), "\n  "))
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	k := &checker{cmdCtx: c, cl: cl, details: map[string]*apigen.ItemDetail{}}
	if err := flows[args[0]].run(k, args[1:]); err != nil {
		return err
	}
	fmt.Fprintf(c.env.Stdout, "%s: %d passed, %d failed\n", args[0], k.passed, k.failed)
	if k.failed > 0 {
		return errSilent
	}
	return nil
}

// sample picks up to n evenly spaced elements.
func sample[T any](s []T, n int) []T {
	if len(s) <= n {
		return s
	}
	out := make([]T, 0, n)
	for i := range n {
		out = append(out, s[i*len(s)/n])
	}
	return out
}

func (k *checker) detail(id string) (*apigen.ItemDetail, error) {
	if d, ok := k.details[id]; ok {
		return d, nil
	}
	r, err := k.cl.GetItemWithResponse(k.ctx, id)
	if err := check(r, err); err != nil {
		return nil, err
	}
	k.details[id] = r.JSON200
	return r.JSON200, nil
}

func (k *checker) listItems(p apigen.ListItemsParams) ([]apigen.ItemSummary, int, error) {
	pages := 0
	items, err := collect[apigen.ItemSummary](func(cur *string) (any, error) {
		pages++
		q := p
		q.Cursor = cur
		return k.cl.ListItemsWithResponse(k.ctx, &q)
	})
	return items, pages, err
}

func ids(items []apigen.ItemSummary) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func i32(p *int32) int32 {
	if p == nil {
		return -1
	}
	return *p
}

func checkBrowse(k *checker, args []string) error {
	fs := k.flags("check browse")
	maxItems := fs.Int("max", 200, "most item details and artwork refs to fetch")
	pageSize := fs.Int("page-size", 7, "small page size for paging checks")
	n := fs.Int("sample", 5, "how many genres, studios, people and titles to sample")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	libs, err := collect[apigen.Library](func(cur *string) (any, error) {
		return k.cl.ListLibrariesWithResponse(k.ctx, &apigen.ListLibrariesParams{Cursor: cur})
	})
	if err != nil {
		k.fail("libraries: %v", err)
		return nil
	}
	k.pass("libraries: %d visible", len(libs))

	small, big := int32(*pageSize), int32(200)
	var all []apigen.ItemSummary
	for _, lib := range libs {
		for _, s := range []apigen.ItemSort{apigen.Title, apigen.Added, apigen.Year, apigen.Premiered, apigen.Rating} {
			name := fmt.Sprintf("library %q sort=%s", lib.Name, s)
			a, pages, err := k.listItems(apigen.ListItemsParams{LibraryID: &lib.ID, Sort: &s, Limit: &small})
			if err != nil {
				k.fail("%s: %v", name, err)
				continue
			}
			b, _, err := k.listItems(apigen.ListItemsParams{LibraryID: &lib.ID, Sort: &s, Limit: &big})
			if err != nil {
				k.fail("%s: %v", name, err)
				continue
			}
			seen := map[string]bool{}
			dups := 0
			for _, id := range ids(a) {
				if seen[id] {
					dups++
				}
				seen[id] = true
			}
			switch {
			case dups > 0:
				k.fail("%s: %d duplicate items across %d pages", name, dups, pages)
			case !slices.Equal(ids(a), ids(b)):
				k.fail("%s: order with page size %d differs from page size %d", name, small, big)
			default:
				k.pass("%s: %d items in %d pages, no duplicates, stable order", name, len(a), pages)
			}
			if s == apigen.Title {
				all = append(all, a...)
			}
		}
	}

	// Details, and series structure.
	fetched, artwork := 0, map[string]apigen.ArtworkRef{}
	addArt := func(a apigen.ItemArtwork) {
		for _, r := range []*apigen.ArtworkRef{a.Poster, a.Backdrop, a.Thumb, a.Logo} {
			if r != nil {
				artwork[r.ID] = *r
			}
		}
	}
	for _, it := range all[:min(len(all), *maxItems)] {
		addArt(it.Artwork)
		d, err := k.detail(it.ID)
		if err != nil {
			k.fail("item %s %q: %v", it.ID, it.Title, err)
			continue
		}
		if d.ID != it.ID || d.Kind != it.Kind {
			k.fail("item %s: detail is %s %s", it.ID, d.Kind, d.ID)
			continue
		}
		fetched++
		addArt(d.Artwork)
		for _, p := range d.People {
			if p.Photo != nil {
				artwork[p.Photo.ID] = *p.Photo
			}
		}
		if d.Kind == apigen.Series {
			k.checkSeries(d)
		}
	}
	k.pass("details: %d of %d items fetched", fetched, len(all))

	// Artwork with ETags.
	refs := make([]apigen.ArtworkRef, 0, len(artwork))
	for _, r := range artwork {
		refs = append(refs, r)
	}
	slices.SortFunc(refs, func(a, b apigen.ArtworkRef) int { return strings.Compare(a.ID, b.ID) })
	okArt := 0
	for _, ref := range refs[:min(len(refs), *maxItems)] {
		if k.checkArtwork(ref) {
			okArt++
		}
	}
	if len(refs) > 0 {
		k.pass("artwork: %d refs returned 200 then 304 in every size", okArt)
	}

	k.checkFilters(*n)

	// Search finds sampled titles.
	var titled []apigen.ItemSummary
	for _, it := range all {
		if it.Kind != apigen.Episode && it.Kind != apigen.Season && it.Kind != apigen.Extra {
			titled = append(titled, it)
		}
	}
	for _, it := range sample(titled, *n) {
		r, err := k.cl.SearchWithResponse(k.ctx, &apigen.SearchParams{Q: it.Title})
		if err := check(r, err); err != nil {
			k.fail("search %q: %v", it.Title, err)
		} else if !slices.Contains(ids(r.JSON200.Items), it.ID) {
			k.fail("search %q: item %s not in %d results", it.Title, it.ID, len(r.JSON200.Items))
		} else {
			k.pass("search %q finds %s", it.Title, it.ID)
		}
	}
	return nil
}

func (k *checker) checkSeries(d *apigen.ItemDetail) {
	name := fmt.Sprintf("series %q", d.Title)
	seasons, err := collect[apigen.ItemSummary](func(cur *string) (any, error) {
		return k.cl.ListItemChildrenWithResponse(k.ctx, d.ID, &apigen.ListItemChildrenParams{Cursor: cur, Limit: ptr(int32(5))})
	})
	if err != nil {
		k.fail("%s children: %v", name, err)
		return
	}
	if d.Seasons != nil && !slices.Equal(ids(*d.Seasons), ids(seasons)) {
		k.fail("%s: detail seasons differ from children", name)
	}
	for i := 1; i < len(seasons); i++ {
		if i32(seasons[i].IndexNumber) <= i32(seasons[i-1].IndexNumber) {
			k.fail("%s: season %d after season %d", name, i32(seasons[i].IndexNumber), i32(seasons[i-1].IndexNumber))
		}
	}
	for _, s := range seasons {
		eps, err := collect[apigen.ItemSummary](func(cur *string) (any, error) {
			return k.cl.ListItemChildrenWithResponse(k.ctx, s.ID, &apigen.ListItemChildrenParams{Cursor: cur, Limit: ptr(int32(5))})
		})
		if err != nil {
			k.fail("%s season %d: %v", name, i32(s.IndexNumber), err)
			continue
		}
		for i := 1; i < len(eps); i++ {
			if i32(eps[i].IndexNumber) < i32(eps[i-1].IndexNumber) {
				k.fail("%s season %d: episode %d after %d", name, i32(s.IndexNumber), i32(eps[i].IndexNumber), i32(eps[i-1].IndexNumber))
			}
		}
	}
	eps, err := collect[apigen.ItemSummary](func(cur *string) (any, error) {
		return k.cl.ListSeriesEpisodesWithResponse(k.ctx, d.ID, &apigen.ListSeriesEpisodesParams{Cursor: cur, Limit: ptr(int32(5))})
	})
	if err != nil {
		k.fail("%s episodes: %v", name, err)
		return
	}
	for i := 1; i < len(eps); i++ {
		a, b := eps[i-1], eps[i]
		if i32(b.SeasonNumber) < i32(a.SeasonNumber) || (i32(b.SeasonNumber) == i32(a.SeasonNumber) && i32(b.IndexNumber) < i32(a.IndexNumber)) {
			k.fail("%s episodes: %s before %s", name, itemTitle(a), itemTitle(b))
			return
		}
	}
	k.pass("%s: %d seasons, %d episodes in order", name, len(seasons), len(eps))
}

func ptr[T any](v T) *T { return &v }

func (k *checker) checkArtwork(ref apigen.ArtworkRef) bool {
	for _, size := range []apigen.ArtworkSize{apigen.ArtworkSizeSmall, apigen.ArtworkSizeMedium, apigen.ArtworkSizeLarge} {
		r, err := k.cl.GetArtworkWithResponse(k.ctx, ref.ID, size, &apigen.GetArtworkParams{})
		if err := check(r, err); err != nil || r.StatusCode() != 200 {
			k.fail("artwork %s/%s: %v", ref.ID, size, err)
			return false
		}
		etag := r.HTTPResponse.Header.Get("ETag")
		if etag == "" || len(r.Body) == 0 {
			k.fail("artwork %s/%s: no ETag or empty body", ref.ID, size)
			return false
		}
		r2, err := k.cl.GetArtworkWithResponse(k.ctx, ref.ID, size, &apigen.GetArtworkParams{IfNoneMatch: &etag})
		if err != nil || r2.StatusCode() != http.StatusNotModified {
			k.fail("artwork %s/%s: If-None-Match did not give 304 (%v)", ref.ID, size, statusOr(r2, err))
			return false
		}
	}
	return true
}

func statusOr(r *apigen.GetArtworkResponse, err error) any {
	if err != nil {
		return err
	}
	return r.StatusCode()
}

// allKinds is every item kind. A genre's or studio's item_count covers
// items of every kind, while /items without `kind` lists only the top-level
// kinds, so the filter checks ask for every kind (see Genre.item_count in
// the spec).
var allKinds = []apigen.ItemKind{apigen.Movie, apigen.Series, apigen.Season, apigen.Episode, apigen.Video, apigen.Channel, apigen.Extra}

// checkFilters asserts that genre, studio and person filters return only
// items whose detail lists that genre, studio or person, and for genres and
// studios exactly as many items as their item_count.
func (k *checker) checkFilters(n int) {
	type filter struct {
		what, id, name string
		count          int // item_count, or -1 when the list has none
		set            func(p *apigen.ListItemsParams)
		has            func(d *apigen.ItemDetail) bool
	}
	var fs []filter
	hasRef := func(refs []apigen.NamedRef, id string) bool {
		return slices.ContainsFunc(refs, func(r apigen.NamedRef) bool { return r.ID == id })
	}
	if gs, err := listGenres(k.cmdCtx, k.cl); err != nil {
		k.fail("genres: %v", err)
	} else {
		for _, g := range sample(gs, n) {
			fs = append(fs, filter{"genre", g.ID, g.Name, int(g.ItemCount), func(p *apigen.ListItemsParams) { p.GenreID = &g.ID },
				func(d *apigen.ItemDetail) bool { return hasRef(d.Genres, g.ID) }})
		}
	}
	if ss, err := listStudios(k.cmdCtx, k.cl); err != nil {
		k.fail("studios: %v", err)
	} else {
		for _, s := range sample(ss, n) {
			fs = append(fs, filter{"studio", s.ID, s.Name, int(s.ItemCount), func(p *apigen.ListItemsParams) { p.StudioID = &s.ID },
				func(d *apigen.ItemDetail) bool { return hasRef(d.Studios, s.ID) }})
		}
	}
	if r, err := k.cl.ListPeopleWithResponse(k.ctx, &apigen.ListPeopleParams{Limit: ptr(int32(100))}); check(r, err) != nil {
		k.fail("people: %v", check(r, err))
	} else {
		for _, p := range sample(r.JSON200.Items, n) {
			fs = append(fs, filter{"person", p.ID, p.Name, -1, func(q *apigen.ListItemsParams) { q.PersonID = &p.ID },
				func(d *apigen.ItemDetail) bool {
					return slices.ContainsFunc(d.People, func(c apigen.Credit) bool { return c.PersonID == p.ID })
				}})
		}
	}
	for _, f := range fs {
		name := fmt.Sprintf("%s %q filter", f.what, f.name)
		kinds := allKinds
		p := apigen.ListItemsParams{Kind: &kinds, Limit: ptr(int32(200))}
		f.set(&p)
		items, _, err := k.listItems(p)
		if err != nil {
			k.fail("%s: %v", name, err)
			continue
		}
		if len(items) == 0 {
			k.fail("%s: no items", name)
			continue
		}
		if f.count >= 0 && len(items) != f.count {
			k.fail("%s: %d items listed, item_count says %d", name, len(items), f.count)
			continue
		}
		bad := 0
		for _, it := range sample(items, n) {
			d, err := k.detail(it.ID)
			if err != nil {
				k.fail("%s: item %s: %v", name, it.ID, err)
				bad++
			} else if !f.has(d) {
				k.fail("%s: item %s %q does not list it", name, it.ID, it.Title)
				bad++
			}
		}
		if bad == 0 {
			k.pass("%s: %d items, sampled details agree", name, len(items))
		}
	}
}

var pathParam = regexp.MustCompile(`\{([a-z_]+)\}`)

// fakeTicket has a ticket's shape (core/edge: 82 bytes, unpadded base64url;
// version 1, the music service, the core's audience) with zero ids and
// MACs, so a ticket route gets past its parser and refuses the MACs. Built
// here because mediavaultctl talks only to the public API.
var fakeTicket = func() string {
	b := make([]byte, 82)
	b[0], b[1] = 1, 2
	return base64.RawURLEncoding.EncodeToString(b)
}()

// ticketRoute reports whether an operation is authorised by a ticket in its
// path rather than a token: every failure there is one uniform 404.
func ticketRoute(op operation) bool { return strings.Contains(op.path, "{ticket}") }

// placeholderID stands for every id in a path: a well-formed id that names
// nothing, so an answer past the access check is the not-found one.
const placeholderID = "00000000-0000-4000-8000-000000000000"

// opRequest builds a request for an operation with placeholder parameters.
func opRequest(k *checker, op operation) (*http.Request, error) {
	path := pathParam.ReplaceAllStringFunc(op.path, func(m string) string {
		switch m {
		case "{root}":
			return "mediavaultctl-check"
		case "{size}":
			return "small"
		case "{service}":
			return "video"
		case "{ticket}":
			return fakeTicket
		}
		return placeholderID
	})
	op.path = path
	u := op.url(k.sess.base)
	if op.query != "" {
		u += "?" + op.query
	}
	var body io.Reader
	if op.body {
		p := op.payload
		if p == "" {
			p = "{}"
		}
		body = strings.NewReader(p)
	}
	req, err := http.NewRequestWithContext(k.ctx, op.method, u, body)
	if err != nil {
		return nil, err
	}
	if op.body {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (k *checker) expect(op operation, who string, doer apigen.HttpRequestDoer, want int) {
	req, err := opRequest(k, op)
	if err != nil {
		k.fail("%s %s: %v", who, op.id, err)
		return
	}
	resp, err := doer.Do(req)
	if err != nil {
		k.fail("%s %s %s %s: %v", who, op.id, op.method, op.path, err)
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	switch {
	case resp.StatusCode != want:
		k.fail("%s %s %s %s: got %d, want %d", who, op.id, op.method, op.path, resp.StatusCode, want)
	case want >= 400 && !strings.HasPrefix(ct, "application/problem+json"):
		k.fail("%s %s %s %s: %d with Content-Type %q, want application/problem+json", who, op.id, op.method, op.path, want, ct)
	default:
		k.pass("%s %s %s %s: %d", who, op.id, op.method, op.path, want)
	}
}

// expectUniform404 checks a ticket route's answer to a made-up ticket: the
// spec promises one 404 with no body (so no problem document and no
// Content-Type) for every failure, which never says why.
func (k *checker) expectUniform404(op operation, who string, doer apigen.HttpRequestDoer) {
	req, err := opRequest(k, op)
	if err != nil {
		k.fail("%s %s: %v", who, op.id, err)
		return
	}
	resp, err := doer.Do(req)
	if err != nil {
		k.fail("%s %s %s %s: %v", who, op.id, op.method, op.path, err)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	switch ct := resp.Header.Get("Content-Type"); {
	case resp.StatusCode != http.StatusNotFound:
		k.fail("%s %s %s %s: got %d, want the uniform 404", who, op.id, op.method, op.path, resp.StatusCode)
	case len(body) != 0 || ct != "":
		k.fail("%s %s %s %s: 404 with %d body bytes and Content-Type %q, want no body", who, op.id, op.method, op.path, len(body), ct)
	default:
		k.pass("%s %s %s %s: uniform 404", who, op.id, op.method, op.path)
	}
}

// sharingChecks are the core API's library and share routes as a signed-in
// user who is not an admin meets them with placeholder ids. A library or a
// share the caller cannot see answers 404 like one that does not exist,
// never 403, so no answer confirms that someone else's exists. The bodies
// are valid, so what answers is the access rule and not the body's checks.
var sharingChecks = []struct {
	id, query, payload string
	want               int
}{
	{id: "listLibraries", want: http.StatusOK},
	// Every library, metadata only, is for admins.
	{id: "listLibraries", query: "all=true", want: http.StatusForbidden},
	// Only an admin names another owner; refused whether or not the
	// caller may create libraries, so nothing is created.
	{id: "createLibrary", payload: `{"name":"mediavaultctl check","kind":"movies","owner_id":"` + placeholderID + `"}`, want: http.StatusForbidden},
	{id: "getLibrary", want: http.StatusNotFound},
	{id: "updateLibrary", payload: `{"name":"mediavaultctl check"}`, want: http.StatusNotFound},
	{id: "deleteLibrary", want: http.StatusNotFound},
	{id: "listShares", want: http.StatusOK},
	{id: "createShare", payload: `{"resource":{"kind":"library","id":"` + placeholderID + `"},"grantee":{"kind":"everyone"},"action":"view"}`, want: http.StatusNotFound},
	{id: "getShare", want: http.StatusNotFound},
	{id: "updateShare", payload: `{"revision":1}`, want: http.StatusNotFound},
	{id: "revokeShare", want: http.StatusNotFound},
	{id: "listSharedWithMe", want: http.StatusOK},
	{id: "getMyAccess", want: http.StatusOK},
	{id: "listShareRecipients", want: http.StatusOK},
}

func coreOperation(id string) (operation, bool) {
	for _, op := range operations {
		if op.base == coreBase && op.id == id {
			return op, true
		}
	}
	return operation{}, false
}

// checkSharing walks sharingChecks, then reads by id what the caller's own
// lists show it: its libraries, the shares on them and the shares it holds
// are each 200, so an owner or grantee is never refused its own.
func (k *checker) checkSharing(ccl *coregen.ClientWithResponses) {
	for _, c := range sharingChecks {
		op, ok := coreOperation(c.id)
		if !ok {
			k.fail("sharing check %s: no such core operation", c.id)
			continue
		}
		op.query, op.payload = c.query, c.payload
		k.expect(op, "user", k.sess, c.want)
	}
	byID := func(id, path string) {
		op, _ := coreOperation(id)
		op.path = path
		k.expect(op, "user", k.sess, http.StatusOK)
	}
	libs, err := ccl.ListLibrariesWithResponse(k.ctx, &coregen.ListLibrariesParams{})
	if err := check(libs, err); err != nil {
		k.fail("user's libraries: %v", err)
	} else {
		for _, l := range sample(libs.JSON200.Items, 3) {
			byID("getLibrary", "/libraries/"+l.ID)
		}
	}
	own, err := ccl.ListSharesWithResponse(k.ctx, &coregen.ListSharesParams{})
	if err := check(own, err); err != nil {
		k.fail("shares on the user's libraries: %v", err)
	} else {
		for _, sh := range sample(own.JSON200.Items, 3) {
			byID("getShare", "/shares/"+sh.ID)
		}
	}
	held, err := ccl.ListSharedWithMeWithResponse(k.ctx, &coregen.ListSharedWithMeParams{})
	if err := check(held, err); err != nil {
		k.fail("shares to the user: %v", err)
	} else {
		for _, e := range sample(held.JSON200.Items, 3) {
			byID("getShare", "/shares/"+e.ShareID)
		}
	}
}

func checkAccess(k *checker, args []string) error {
	if _, err := parse(k.flags("check access"), args, 0, 0); err != nil {
		return err
	}
	ccl, err := k.coreClient()
	if err != nil {
		return err
	}
	me, err := ccl.GetMeWithResponse(k.ctx)
	if err := check(me, err); err != nil {
		k.fail("signed-in profile: %v", err)
		return nil
	}
	if me.JSON200.IsAdmin {
		k.fail("profile %q is signed in as admin %s; sign in a non-admin user", k.g.profile, me.JSON200.DisplayName)
		return nil
	}
	anon := logDoer{c: k.cmdCtx}
	for _, op := range operations {
		switch op.class {
		case classAdmin:
			k.expect(op, "user", k.sess, http.StatusForbidden)
			k.expect(op, "anonymous", anon, http.StatusUnauthorized)
		case classUser:
			k.expect(op, "anonymous", anon, http.StatusUnauthorized)
		case classPublic:
			if ticketRoute(op) {
				k.expectUniform404(op, "anonymous", anon)
			} else if op.method == "GET" && op.id != "oidcCallback" {
				k.expect(op, "anonymous", anon, http.StatusOK)
			}
		}
	}
	k.checkSharing(ccl)
	// Signed media routes (play sessions' and download grants') are not
	// operations of the spec: a made-up signature is the same 404 for
	// every resource, without a token.
	fakeSig := strings.Repeat("A", 54)
	for _, res := range []string{"file", "hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "subs/e0.vtt"} {
		op := operation{id: "signed " + res, method: "GET", path: "/play/{play_session_id}/" + fakeSig + "/" + res}
		k.expect(op, "anonymous", anon, http.StatusNotFound)
	}
	dlSig := strings.Repeat("A", 43)
	for _, res := range []string{"hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "subs/e0.vtt"} {
		op := operation{id: "signed download " + res, method: "GET", path: "/dl/{download_id}/" + dlSig + "/" + res}
		k.expect(op, "anonymous", anon, http.StatusNotFound)
	}
	return nil
}
