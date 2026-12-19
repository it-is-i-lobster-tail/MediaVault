package edgecore

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

func (e *invEnv) placeAll(lib string) {
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = serve("")
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals)}
	})
}

// TestInventoryPaging: boundary page sizes, an empty set, exactly limit
// entries, and what a pull sees when the catalog changes between pages.
func TestInventoryPaging(t *testing.T) {
	e := newInvEnv(t)
	lib := e.library("movies", "vault")
	e.placeAll(lib)

	a, p := e.page("", "")
	if a.status != 200 || len(p.Items) != 0 || p.NextCursor != nil || a.header.Get("ETag") == "" {
		t.Fatalf("empty set: %d %s", a.status, a.body)
	}
	emptyTag := a.header.Get("ETag")
	if a, _ = e.page("", emptyTag); a.status != http.StatusNotModified {
		t.Fatalf("empty set If-None-Match: %d", a.status)
	}

	var all []string
	for range 6 {
		all = append(all, e.blob(lib, blobs.Original, "committed", false))
	}
	slices.Sort(all)
	// Exactly limit entries: one page, no cursor.
	if _, p = e.page("?limit=6", ""); len(p.Items) != 6 || p.NextCursor != nil {
		t.Fatalf("exactly limit: %d items, cursor %v", len(p.Items), p.NextCursor)
	}
	// limit 1 and 1000 are accepted.
	for _, l := range []string{"1", "1000"} {
		if a, _ = e.page("?limit="+l, ""); a.status != 200 {
			t.Fatalf("limit %s: %d", l, a.status)
		}
	}
	// A write between pages: the later page reads the live catalog but
	// repeats the first page's ETag.
	a, p = e.page("?limit=3", "")
	tag := a.header.Get("ETag")
	e.exec(`UPDATE blobs SET damaged_at = 1 WHERE id = ?`, all[4])
	a, p2 := e.page("?limit=3&cursor="+url.QueryEscape(*p.NextCursor), "")
	if a.header.Get("ETag") != tag {
		t.Errorf("later page changed the pull's ETag")
	}
	if slices.Contains(ids(p2.Items), all[4]) {
		t.Errorf("a blob damaged between pages is still listed")
	}
	if a, _ = e.page("", ""); a.header.Get("ETag") == tag {
		t.Errorf("the next pull has the same ETag after a blob went damaged")
	}
}

// TestInventoryNoLeaks: no library id, name or blob state in the logs.
func TestInventoryNoLeaks(t *testing.T) {
	e := newInvEnv(t)
	lib := e.library("movies", "vault")
	e.blob(lib, blobs.Original, "committed", false)
	e.placeAll(lib)
	e.pull(1)
	e.page("?cursor=garbage", "")
	if l := e.logs.String(); strings.Contains(l, lib) || strings.Contains(l, "Secret Library Name") {
		t.Fatalf("log names a library: %s", l)
	}
}

type countingCatalog struct {
	Catalog
	calls int
}

func (c *countingCatalog) ListSound(ctx context.Context, q blobs.SoundQuery) ([]blobs.Sound, error) {
	c.calls++
	return c.Catalog.ListSound(ctx, q)
}

// TestInventoryScale reads a 20000-blob catalog: time, memory, catalog
// reads and the query plan are logged, and the answer is checked.
func TestInventoryScale(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	cc := &countingCatalog{}
	e := newLinkEnv(t, func(d *Deps) { cc.Catalog = blobs.New(d.DB, nil, nil, nil); d.Catalog = cc })
	r := e.enrol(e.addEdge(edgeA))
	env := &invEnv{linkEnv: e, cred: r.Credential, policy: edge.Default()}
	lib, noise := env.library("movies", "vault"), env.library("movies", "vault")
	err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error {
		for i := range scaleN() {
			l, st := lib, "committed"
			if i%2 == 1 {
				l = noise
			}
			if i%10 == 0 {
				st = "retired"
			}
			var exp any
			if st != "committed" {
				exp = int64(9_000_000_000_000)
			}
			if _, err := tx.ExecContext(context.Background(), `INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
				kek_generation, wrapped_dek, created_at, expires_at) VALUES (?, ?, 'original', ?, 10, ?, 100, ?, 1, ?, 1, ?)`,
				db.NewID(), l, st, make([]byte, 48), make([]byte, 48), make([]byte, 60), exp); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	env.placeAll(lib)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	cc.calls = 0
	start := time.Now()
	a, p := env.page("?limit=200", "")
	el := time.Since(start)
	runtime.ReadMemStats(&m1)
	t.Logf("first page over %d blobs: %v, %d catalog reads, %d KiB allocated, %d items, status %d",
		scaleN(), el, cc.calls, (m1.TotalAlloc-m0.TotalAlloc)/1024, len(p.Items), a.status)
	start = time.Now()
	items, _ := env.pull(1000)
	t.Logf("full pull at limit 1000: %v, %d items", time.Since(start), len(items))
	if want := scaleN() * 2 / 5; len(items) != want {
		t.Errorf("want %d items, got %d", want, len(items))
	}
	explain := "EXPLAIN QUERY PLAN "
	if db.DialectOf(e.d) != db.SQLite {
		explain = "EXPLAIN (ANALYZE, BUFFERS) "
	}
	rows, err := e.d.QueryContext(context.Background(), explain+`SELECT id, kind, cipher_size, cipher_sha384 FROM blobs
WHERE library_id = ?1 AND state = 'committed' AND id > ?2
  AND damaged_at IS NULL
  AND ((CAST(?3 AS INTEGER) = 1 AND kind IN ('original', 'podcast'))
    OR (CAST(?4 AS INTEGER) = 1 AND kind IN ('rendition', 'subtitle'))
    OR (CAST(?5 AS INTEGER) = 1 AND kind = 'artwork'))
ORDER BY id
LIMIT ?6`, lib, "", 1, 0, 0, 1001)
	if err != nil {
		t.Logf("explain: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		_ = rows.Scan(ptrs...)
		t.Logf("plan: %v", vals)
	}
}

// scaleN is the catalog size of TestInventoryScale (20000; the
// MEDIAVAULT_SCALE_N variable raises it for a one-off measurement).
func scaleN() int {
	if v, err := strconv.Atoi(os.Getenv("MEDIAVAULT_SCALE_N")); err == nil && v > 0 {
		return v
	}
	return 20000
}

// TestInventoryTrailingEmptyPage: a later page that ends the list has no
// cursor, even when it is full.
func TestInventoryTrailingEmptyPage(t *testing.T) {
	e := newInvEnv(t)
	lib := e.library("movies", "vault")
	e.placeAll(lib)
	for range 6 {
		e.blob(lib, blobs.Original, "committed", false)
	}
	// Later pages: a last page of exactly limit entries must not leave a
	// cursor to an empty page.
	_, p := e.page("?limit=3", "")
	_, p2 := e.page("?limit=3&cursor="+url.QueryEscape(*p.NextCursor), "")
	if len(p2.Items) != 3 || p2.NextCursor != nil {
		t.Errorf("second page of exactly two full pages: %d items, next cursor %v (a trailing empty page)", len(p2.Items), p2.NextCursor != nil)
	}
}

// TestInventoryPodcastAndPlacementOrder: podcast audio is an original;
// a library placed under the wrong service first and the right one second
// still lists under the right one.
func TestInventoryPodcastAndPlacementOrder(t *testing.T) {
	e := newInvEnv(t)
	pod := e.library("podcasts", "vault")
	ep := e.blob(pod, blobs.Podcast, "committed", false)
	films := e.library("movies", "vault")
	f := e.blob(films, blobs.Original, "committed", false)
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Podcasts = serve("")
		p.Services.Music = serve("")
		p.Services.Video = serve("")
		p.Placements = []edge.Placement{
			place(edge.Podcasts, pod, edge.TierHot, edge.ObjectsOriginals),
			place(edge.Music, films, edge.TierHot, edge.ObjectsOriginals), // wrong kind, first
			place(edge.Video, films, edge.TierCold, edge.ObjectsOriginals),
		}
	})
	items, _ := e.pull(10)
	got := map[string]edgegen.EdgeService{}
	for _, it := range items {
		got[it.ObjectID] = it.Service
		if it.ObjectID == f && it.Tier != edgegen.EdgeTierCold {
			t.Errorf("the wrong-kind placement's hot tier counted: %s", it.Tier)
		}
	}
	if got[ep] != edgegen.EdgeServicePodcasts {
		t.Errorf("podcast audio: %v", got)
	}
	if got[f] != edgegen.EdgeServiceVideo {
		t.Errorf("a valid video placement of a library is lost when a wrong-kind placement of it comes first: %v", got)
	}
}
