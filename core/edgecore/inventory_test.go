package edgecore

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// invEnv is an enrolled edge over a catalog the test fills row by row.
type invEnv struct {
	*linkEnv
	cred   string
	policy edge.Policy
	libs   *libraryMaker // made on first use unless set
}

func newInvEnv(t *testing.T) *invEnv {
	t.Helper()
	e := newLinkEnv(t, func(d *Deps) { d.Catalog = blobs.New(d.DB, nil, nil, nil) })
	r := e.enrol(e.addEdge(edgeA))
	return &invEnv{linkEnv: e, cred: r.Credential, policy: edge.Default()}
}

func (e *invEnv) exec(q string, args ...any) {
	e.t.Helper()
	err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), q, args...)
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// library adds a library of kind and mode; native ones too, as the
// database allows them while the API refuses them.
func (e *invEnv) library(kind, mode string) string {
	return e.libraryOf("", kind, mode)
}

// libraryOf adds a library owner owns (the maker's admin when "").
func (e *invEnv) libraryOf(owner, kind, mode string) string {
	if e.libs == nil {
		e.libs = newLibraryMaker(e.t, e.d, nil)
	}
	name := "Secret Library Name " + db.NewID()
	if mode == "native" {
		return e.libs.addNative(owner, kind, name)
	}
	return e.libs.add(owner, kind, name)
}

// blob adds a catalog row: state committed, staging or retired; damaged
// marks it.
func (e *invEnv) blob(lib string, kind blobs.Kind, state string, damaged bool) string {
	id := db.NewID()
	sum := sha512.Sum384([]byte(id))
	var exp, dmg any
	if state != "committed" {
		exp = int64(9_000_000_000_000)
	}
	if damaged {
		dmg = int64(5)
	}
	e.exec(`INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
		kek_generation, wrapped_dek, created_at, expires_at, damaged_at) VALUES (?, ?, ?, ?, 10, ?, 100, ?, 1, ?, 1, ?, ?)`,
		id, lib, string(kind), state, sum[:], sum[:], make([]byte, 60), exp, dmg)
	return id
}

func (e *invEnv) setPolicy(change func(p *edge.Policy)) {
	e.t.Helper()
	change(&e.policy)
	e.policy.Revision++
	b, err := json.Marshal(e.policy)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := edge.DecodePolicy(b); err != nil {
		e.t.Fatalf("test policy: %v", err)
	}
	e.exec(`UPDATE edges SET policy = ?, policy_revision = ? WHERE id = ?`, string(b), e.policy.Revision, edgeA)
}

func place(sv edge.Service, lib, tier, objects string) edge.Placement {
	return edge.Placement{ID: db.NewID(), Service: sv, Scope: edge.ScopeLibrary, RefID: lib, Tier: tier, Objects: objects}
}

func serve(artwork string) *edge.ServicePolicy {
	return &edge.ServicePolicy{Mode: edge.ModeServe, Artwork: artwork}
}

func (e *invEnv) page(query, inm string) (answer, edgegen.InventoryPage) {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/edge/v1/inventory"+query, nil)
	req.Header.Set("Authorization", "Bearer "+e.cred)
	if inm != "" {
		req.Header.Set("If-None-Match", inm)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	a := answer{resp.StatusCode, resp.Header, b.Bytes()}
	var p edgegen.InventoryPage
	if a.status == http.StatusOK {
		if err := json.Unmarshal(a.body, &p); err != nil {
			e.t.Fatal(err)
		}
	}
	return a, p
}

// pull reads every page at limit n and returns the items and the ETag,
// checking that every page repeats the first page's.
func (e *invEnv) pull(n int) ([]edgegen.InventoryItem, string) {
	e.t.Helper()
	var all []edgegen.InventoryItem
	q := "?limit=" + strconv.Itoa(n)
	tag := ""
	for {
		a, p := e.page(q, "")
		if a.status != http.StatusOK {
			e.t.Fatalf("inventory: %d %s", a.status, a.body)
		}
		got := a.header.Get("ETag")
		if tag == "" {
			tag = got
		} else if got != tag {
			e.t.Fatalf("a later page's ETag %s is not the first page's %s", got, tag)
		}
		if len(p.Items) > n {
			e.t.Fatalf("%d items on a page of %d", len(p.Items), n)
		}
		all = append(all, p.Items...)
		if p.NextCursor == nil {
			return all, tag
		}
		q = "?limit=" + strconv.Itoa(n) + "&cursor=" + url.QueryEscape(*p.NextCursor)
	}
}

func ids(items []edgegen.InventoryItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ObjectID
	}
	return out
}

func sorted(v ...string) []string {
	v = slices.Clone(v)
	slices.Sort(v)
	return v
}

// TestInventorySelection: the inventory is the placements of services in
// serve mode intersected with committed, sound blobs of vault libraries,
// by the placement's objects and the artwork setting.
func TestInventorySelection(t *testing.T) {
	e := newInvEnv(t)
	films, shows, other := e.library("movies", "vault"), e.library("shows", "vault"), e.library("youtube", "vault")
	songs, native := e.library("music", "vault"), e.library("movies", "native")

	filmOriginal := e.blob(films, blobs.Original, "committed", false)
	filmArt := e.blob(films, blobs.Artwork, "committed", false)
	e.blob(films, blobs.Rendition, "committed", false) // originals only
	e.blob(films, blobs.Subtitle, "committed", false)
	e.blob(films, blobs.Sidecar, "committed", false) // never
	e.blob(films, blobs.Original, "staging", false)
	e.blob(films, blobs.Original, "retired", false)
	e.blob(films, blobs.Original, "committed", true) // damaged
	showOriginal := e.blob(shows, blobs.Original, "committed", false)
	showRendition := e.blob(shows, blobs.Rendition, "committed", false)
	showSubtitle := e.blob(shows, blobs.Subtitle, "committed", false)
	showArt := e.blob(shows, blobs.Artwork, "committed", false)
	e.blob(shows, blobs.Sidecar, "committed", false)
	e.blob(other, blobs.Original, "committed", false) // not placed
	otherArt := e.blob(other, blobs.Artwork, "committed", false)
	e.blob(songs, blobs.Original, "committed", false) // music passes
	e.blob(native, blobs.Original, "committed", false)
	e.blob(native, blobs.Artwork, "committed", false)

	// A new edge holds nothing.
	if items, _ := e.pull(50); len(items) != 0 {
		t.Fatalf("a new edge's inventory: %v", items)
	}

	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = serve("")
		p.Services.Music = &edge.ServicePolicy{Mode: edge.ModePass}
		p.Placements = []edge.Placement{
			place(edge.Video, films, edge.TierCold, edge.ObjectsOriginals),
			place(edge.Video, shows, edge.TierCold, edge.ObjectsAll),
			place(edge.Video, shows, edge.TierHot, edge.ObjectsOriginals), // hot wins
			place(edge.Music, songs, edge.TierHot, edge.ObjectsAll),
			place(edge.Video, native, edge.TierHot, edge.ObjectsAll),
		}
	})
	items, _ := e.pull(50)
	want := sorted(filmOriginal, filmArt, showOriginal, showRendition, showSubtitle, showArt)
	if !slices.Equal(ids(items), want) {
		t.Fatalf("inventory %v, want %v", ids(items), want)
	}
	for _, it := range items {
		wantTier := edgegen.EdgeTierHot
		if it.ObjectID == filmOriginal || it.ObjectID == filmArt {
			wantTier = edgegen.EdgeTierCold
		}
		// Counted under the first placement of the entry's tier.
		wantPl := e.policy.Placements[2].ID
		if wantTier == edgegen.EdgeTierCold {
			wantPl = e.policy.Placements[0].ID
		}
		sum := sha512.Sum384([]byte(it.ObjectID))
		if it.Service != edgegen.EdgeServiceVideo || it.Tier != wantTier || it.Size != 100 || it.Digest != hex.EncodeToString(sum[:]) ||
			it.PlacementID == nil || *it.PlacementID != wantPl {
			t.Errorf("entry %+v", it)
		}
	}

	// Artwork all adds every vault video library's artwork, cold; never a
	// native library's. Artwork off drops placed libraries' artwork.
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = serve(edge.ArtworkAll) })
	items, _ = e.pull(50)
	if want := sorted(filmOriginal, filmArt, showOriginal, showRendition, showSubtitle, showArt, otherArt); !slices.Equal(ids(items), want) {
		t.Fatalf("artwork all: %v, want %v", ids(items), want)
	}
	for _, it := range items {
		if it.ObjectID == otherArt && (it.Tier != edgegen.EdgeTierCold || it.PlacementID != nil) {
			t.Errorf("unplaced artwork in tier %s", it.Tier)
		}
	}
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = serve(edge.ArtworkOff) })
	items, _ = e.pull(50)
	if want := sorted(filmOriginal, showOriginal, showRendition, showSubtitle); !slices.Equal(ids(items), want) {
		t.Fatalf("artwork off: %v, want %v", ids(items), want)
	}

	// A body names no library, title or key: only the five fields and the
	// placement's id, which is the policy's.
	a, _ := e.page("", "")
	if bytes.Contains(a.body, []byte("Secret Library Name")) || bytes.Contains(a.body, []byte(films)) {
		t.Fatalf("the inventory names a library: %s", a.body)
	}
	var raw struct{ Items []map[string]any }
	_ = json.Unmarshal(a.body, &raw)
	for _, it := range raw.Items {
		pl, _ := it["placement_id"].(string)
		if len(it) != 6 || !slices.ContainsFunc(e.policy.Placements, func(p edge.Placement) bool { return p.ID == pl }) {
			t.Fatalf("an entry has fields %v", it)
		}
	}

	// Pass or off: nothing, placements and all.
	for _, mode := range []string{edge.ModePass, edge.ModeOff} {
		e.setPolicy(func(p *edge.Policy) { p.Services.Video = &edge.ServicePolicy{Mode: mode} })
		if items, _ := e.pull(50); len(items) != 0 {
			t.Fatalf("video %s: %v", mode, ids(items))
		}
	}

	// Music served: its placement counts, a video library placed under
	// music (a kind that is not the service's) never does.
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Music = serve("")
		p.Placements = append(p.Placements, place(edge.Music, films, edge.TierHot, edge.ObjectsAll))
	})
	items, _ = e.pull(50)
	if len(items) != 1 || items[0].Service != edgegen.EdgeServiceMusic {
		t.Fatalf("music: %+v", items)
	}
}

// TestInventoryETag: the ETag is one value over a whole pull, answers 304
// on a first page, and changes when the list does and only then.
func TestInventoryETag(t *testing.T) {
	e := newInvEnv(t)
	lib, unplaced := e.library("movies", "vault"), e.library("movies", "vault")
	var placed []string
	for range 7 {
		placed = append(placed, e.blob(lib, blobs.Original, "committed", false))
	}
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = serve("")
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals)}
	})
	items, tag := e.pull(3)
	if !slices.Equal(ids(items), sorted(placed...)) {
		t.Fatalf("paged pull %v, want %v", ids(items), sorted(placed...))
	}
	if whole, wholeTag := e.pull(1000); !slices.Equal(ids(whole), ids(items)) || wholeTag != tag {
		t.Fatal("a pull in one page differs from a paged one")
	}

	a, _ := e.page("?limit=3", tag)
	if a.status != http.StatusNotModified || a.header.Get("ETag") != tag || len(a.body) != 0 {
		t.Fatalf("If-None-Match on the first page: %d %v", a.status, a.header)
	}
	_, p := e.page("?limit=3", "")
	a, _ = e.page("?limit=3&cursor="+url.QueryEscape(*p.NextCursor), tag)
	if a.status != http.StatusOK {
		t.Fatalf("If-None-Match on a later page: %d", a.status)
	}

	same := func(why string) {
		t.Helper()
		if _, got := e.pull(3); got != tag {
			t.Fatalf("%s changed the ETag", why)
		}
	}
	changed := func(why string) {
		t.Helper()
		_, got := e.pull(3)
		if got == tag {
			t.Fatalf("%s did not change the ETag", why)
		}
		tag = got
	}
	e.blob(unplaced, blobs.Original, "committed", false)
	e.blob(lib, blobs.Original, "staging", false)
	e.setPolicy(func(p *edge.Policy) { p.Services.Video.OnMiss = edge.OnMissDeny })
	same("a blob outside the set, a staging blob and an unrelated policy change")

	e.exec(`UPDATE blobs SET state = 'retired', expires_at = 1 WHERE id = ?`, placed[0])
	changed("a retired blob")
	e.exec(`UPDATE blobs SET damaged_at = 1 WHERE id = ?`, placed[1])
	changed("a damaged blob")
	e.setPolicy(func(p *edge.Policy) { p.Placements[0].Tier = edge.TierHot })
	changed("a tier change")
	e.blob(lib, blobs.Original, "committed", false)
	changed("a new committed blob")
	e.setPolicy(func(p *edge.Policy) { p.Placements = []edge.Placement{} })
	changed("a removed placement")
}

// TestInventoryRefusals: malformed or foreign cursors and limits are 400;
// a revoked edge, or no credential, is 401; no catalog is 503.
func TestInventoryRefusals(t *testing.T) {
	e := newInvEnv(t)
	lib := e.library("movies", "vault")
	for range 3 {
		e.blob(lib, blobs.Original, "committed", false)
	}
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = serve("")
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals)}
	})
	_, p := e.page("?limit=1", "")
	if p.NextCursor == nil {
		t.Fatal("no next cursor")
	}
	var good inventoryCursor
	if err := auth.DecodeCursor(*p.NextCursor, &good); err != nil {
		t.Fatal(err)
	}
	forge := func(change func(c *inventoryCursor)) string {
		c := good
		change(&c)
		return auth.EncodeCursor(c)
	}
	bad := []string{
		"", "!!!", strings.Repeat("A", 2000),
		base64.RawURLEncoding.EncodeToString([]byte("not json")),
		forge(func(c *inventoryCursor) { c.List = "users" }),
		forge(func(c *inventoryCursor) { c.Edge = edgeB }),
		forge(func(c *inventoryCursor) { c.After = "../" + c.After[3:] }),
		forge(func(c *inventoryCursor) { c.After = strings.ToUpper(c.After) }),
		forge(func(c *inventoryCursor) { c.Tag = `"short"` }),
		forge(func(c *inventoryCursor) { c.Tag = "x" + c.Tag[1:] }),
	}
	for _, c := range bad {
		a, _ := e.page("?cursor="+url.QueryEscape(c), "")
		e.problem(a, 400, "invalid_cursor")
	}
	// A keyset the edge wrote itself still cuts only its own set.
	a, p2 := e.page("?cursor="+url.QueryEscape(forge(func(c *inventoryCursor) { c.After = "00000000-0000-4000-8000-000000000000" })), "")
	if a.status != 200 || len(p2.Items) != 3 {
		t.Fatalf("a made-up keyset: %d %s", a.status, a.body)
	}
	for _, l := range []string{"0", "1001", "-1", "x"} {
		a, _ := e.page("?limit="+l, "")
		e.problem(a, 400, "invalid_request")
	}

	cred := e.cred
	e.cred = ""
	a, _ = e.page("", "")
	e.problem(a, 401, "unauthenticated")
	e.cred = cred
	if err := write(t, e.d, func(q *edgedb.Queries) error { _, err := q.RevokeEdge(context.Background(), edgeA); return err }); err != nil {
		t.Fatal(err)
	}
	a, _ = e.page("", "")
	if a.status != 401 {
		t.Fatalf("a revoked edge: %d %s", a.status, a.body)
	}

	n := newLinkEnv(t)
	r := n.enrol(n.addEdge(edgeA))
	e2 := &invEnv{linkEnv: n, cred: r.Credential}
	a, _ = e2.page("", "")
	e2.problem(a, 503, "unavailable")
}
