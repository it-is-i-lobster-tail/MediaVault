package scan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// ttWorker is a programmable fake media worker. Probe and Image behaviour
// can be replaced per test; the defaults answer instantly and validly.
type ttWorker struct {
	mu      sync.Mutex
	probeFn func(w http.ResponseWriter, r *http.Request, req worker.ProbeRequest)
	imageFn func(w http.ResponseWriter, r *http.Request, req worker.ImageRequest)
	// before runs at the start of every probe and image request.
	before func(kind, path string)

	probes, images atomic.Int64
	probePaths     []string
	imageReqs      []worker.ImageRequest
}

func (f *ttWorker) set(fn func(*ttWorker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *ttWorker) probed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.probePaths...)
}

func (f *ttWorker) imaged() []worker.ImageRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]worker.ImageRequest(nil), f.imageReqs...)
}

func ttErr(w http.ResponseWriter, status int, code, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(worker.ErrorBody{Code: code, Message: msg})
}

// ttJPEG is a minimal byte string that starts and ends like a JPEG.
func ttJPEG(tag string) []byte { return []byte("\xff\xd8\xff\xe0" + tag + "\xff\xd9") }

// ttJPEGSized is a minimal JPEG the scanner's checks accept: SOI, a comment
// holding tag, a baseline frame header of w x h, EOI. No pixels.
func ttJPEGSized(w, h int, tag string) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xFE, byte((len(tag) + 2) >> 8), byte(len(tag) + 2)}
	b = append(b, tag...)
	return append(b, 0xFF, 0xC0, 0, 17, 8, byte(h>>8), byte(h), byte(w>>8), byte(w), 3, 1, 0x22, 0, 2, 0x11, 1, 3, 0x11, 1, 0xFF, 0xD9)
}

func ttDefaultProbe(w http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
	_ = json.NewEncoder(w).Encode(worker.ProbeResult{Container: "mkv", DurationMS: 60000, BitRate: 1000,
		Video: []worker.VideoStream{{Codec: "h264", Width: 640, Height: 360}}})
}

func ttDefaultImage(w http.ResponseWriter, _ *http.Request, req worker.ImageRequest) {
	res := worker.ImageResult{SourceWidth: 2000, SourceHeight: 1000}
	for _, wd := range req.Widths {
		res.Images = append(res.Images, worker.Image{Width: wd, Height: wd / 2, JPEG: ttJPEGSized(wd, wd/2, fmt.Sprintf("%s|%s|%d", req.Source, req.Path, wd))})
	}
	_ = json.NewEncoder(w).Encode(res)
}

func (f *ttWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	pfn, ifn, before := f.probeFn, f.imageFn, f.before
	f.mu.Unlock()
	switch r.URL.Path {
	case worker.PathProbe:
		var req worker.ProbeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.probes.Add(1)
		f.mu.Lock()
		f.probePaths = append(f.probePaths, req.Path)
		f.mu.Unlock()
		if before != nil {
			before("probe", req.Path)
		}
		if pfn == nil {
			pfn = ttDefaultProbe
		}
		pfn(w, r, req)
	case worker.PathImage:
		var req worker.ImageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.images.Add(1)
		f.mu.Lock()
		f.imageReqs = append(f.imageReqs, req)
		f.mu.Unlock()
		if before != nil {
			before("image", req.Path)
		}
		if ifn == nil {
			ifn = ttDefaultImage
		}
		ifn(w, r, req)
	default:
		http.NotFound(w, r)
	}
}

// ttEnv is a scan service over a temp media root, a temp data dir, a file
// database and a programmable worker.
type ttEnv struct {
	t     *testing.T
	media string
	data  string
	d     *sql.DB
	st    *library.Store
	svc   *scanfw.Service
	w     *ttWorker
	hs    *httptest.Server
	tr    *http.Transport
	clock *librarytest.Clock
	dbDir string
}

type ttOpts struct {
	concurrency int
	noWorker    bool
	deadWorker  bool
	grace       time.Duration // Deps.MissingGrace
}

func ttNew(t *testing.T, mods ...func(*ttOpts)) *ttEnv {
	t.Helper()
	o := &ttOpts{concurrency: 3}
	for _, m := range mods {
		m(o)
	}
	ctx := context.Background()
	e := &ttEnv{t: t, media: t.TempDir(), data: t.TempDir(), dbDir: t.TempDir(), w: &ttWorker{},
		clock: librarytest.NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}
	d, err := db.Open(ctx, filepath.Join(e.dbDir, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	e.d = d
	e.st = librarytest.NewStore(d, e.clock.Now)
	librarytest.StartSearch(t, e.st)
	librarytest.CatchUpSearch(t, e.st)
	e.hs = httptest.NewServer(e.w)
	t.Cleanup(e.hs.Close)
	e.tr = &http.Transport{}
	t.Cleanup(e.tr.CloseIdleConnections)
	deps := Deps{Store: e.st, Roots: map[string]string{"m": e.media}, DataDir: e.data,
		Logger: slog.New(slog.DiscardHandler), Concurrency: o.concurrency, RetryBase: time.Millisecond, MissingGrace: o.grace}
	if !o.noWorker {
		deps.Worker = worker.NewClient(e.hs.URL, &http.Client{Transport: e.tr})
	}
	if o.deadWorker {
		e.hs.Close()
	}
	svc, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		svc.Close(cctx)
	})
	e.svc = svc
	return e
}

func (e *ttEnv) abs(rel string) string { return filepath.Join(e.media, filepath.FromSlash(rel)) }

func (e *ttEnv) put(rel, content string) {
	e.t.Helper()
	p := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// putBig makes a sparse file of n bytes.
func (e *ttEnv) putBig(rel string, n int64) {
	e.t.Helper()
	p := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	f, err := os.Create(p)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := f.Truncate(n); err != nil {
		e.t.Fatal(err)
	}
	f.Close()
}

func (e *ttEnv) mv(from, to string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.abs(to)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(e.abs(from), e.abs(to)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ttEnv) rm(rel string) {
	e.t.Helper()
	if err := os.RemoveAll(e.abs(rel)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ttEnv) touch(rel string, tm time.Time) {
	e.t.Helper()
	if err := os.Chtimes(e.abs(rel), tm, tm); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ttEnv) mkLib(name, kind, path string) library.Library {
	e.t.Helper()
	if path == "" {
		path = "."
	}
	if path != "." {
		if err := os.MkdirAll(e.abs(path), 0o755); err != nil {
			e.t.Fatal(err)
		}
	}
	l, err := librarytest.CreateLibrary(context.Background(), e.st, name, kind, []library.Folder{{Root: "m", Path: path}})
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

// startWait starts a scan and waits for it; the returned scan is as stored.
func (e *ttEnv) startWait(libID string) scanfw.Scan {
	e.t.Helper()
	ctx := context.Background()
	sc, err := e.svc.Start(ctx, libID)
	if err != nil {
		e.t.Fatalf("start: %v", err)
	}
	return e.waitScan(sc.ID)
}

func (e *ttEnv) waitScan(id string) scanfw.Scan {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := e.svc.Wait(ctx, id); err != nil {
		e.t.Fatalf("wait: %v", err)
	}
	sc, err := e.st.GetScan(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return sc
}

// scan runs a scan that must end done.
func (e *ttEnv) scan(libID string) scanfw.Scan {
	e.t.Helper()
	sc := e.startWait(libID)
	if sc.State != scanfw.Done {
		e.t.Fatalf("scan state %s: %s", sc.State, sc.Error)
	}
	return sc
}

// entries returns a scan's whole report as "code rel" strings.
func (e *ttEnv) entries(scanID string) []scanfw.Entry {
	e.t.Helper()
	var out []scanfw.Entry
	cur := ""
	for {
		p, err := e.st.ListScanEntries(context.Background(), scanID, "", library.Page{Cursor: cur, Limit: 200})
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, p.Entries...)
		if p.NextCursor == "" {
			return out
		}
		cur = p.NextCursor
	}
}

// ttReportHas looks for an entry. Report paths are "root:path"; a rel
// without a root is taken to be in the harness's media root "m".
func ttReportHas(entries []scanfw.Entry, code, rel string) bool {
	if rel != "" && !strings.Contains(rel, ":") {
		rel = "m:" + rel
	}
	for _, x := range entries {
		if x.Code == code && (rel == "" || x.RelPath == rel) {
			return true
		}
	}
	return false
}

func ttCodes(entries []scanfw.Entry) string {
	var b strings.Builder
	for _, x := range entries {
		fmt.Fprintf(&b, "%s %q\n", x.Code, x.RelPath)
	}
	return b.String()
}

func (e *ttEnv) str(q string, args ...any) string {
	e.t.Helper()
	var s sql.NullString
	if err := e.d.QueryRow(q, args...).Scan(&s); err != nil && err != sql.ErrNoRows {
		e.t.Fatalf("%s: %v", q, err)
	}
	return s.String
}

func (e *ttEnv) num(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.d.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// itemByTitle returns the id of the one item of a kind with a title ("" if none).
func (e *ttEnv) itemByTitle(libID, kind, title string) string {
	e.t.Helper()
	return e.str(`SELECT id FROM items WHERE library_id=? AND kind=? AND title=? ORDER BY added_at, id LIMIT 1`, libID, kind, title)
}

// itemOfFile returns the item a file (by rel path) is attached to.
func (e *ttEnv) itemOfFile(rel string) string {
	e.t.Helper()
	return e.str(`SELECT item_id FROM media_files WHERE rel_path=?`, rel)
}

func (e *ttEnv) itemCount(libID string) int {
	return e.num(`SELECT count(*) FROM items WHERE library_id=?`, libID)
}

func (e *ttEnv) user(name string) access.Set {
	e.t.Helper()
	id := "u-" + name
	librarytest.CreateUser(e.t, e.d, id, name, true)
	return librarytest.All(e.d, id)
}

// setWatched marks an item played+favourite with a resume position.
func (e *ttEnv) setWatched(a access.Set, itemID string, pos int64) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.st.SetPlayed(ctx, a, itemID, true); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.SetFavourite(ctx, a, itemID, true); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.d.Exec(`UPDATE user_data SET position_ms=? WHERE user_id=? AND item_id=?`, pos, a.UserID, itemID); err != nil {
		e.t.Fatal(err)
	}
}

// wantWatched fails unless the item still carries what setWatched wrote.
func (e *ttEnv) wantWatched(a access.Set, itemID string, pos int64, what string) {
	e.t.Helper()
	var played, fav, p int64
	err := e.d.QueryRow(`SELECT played, favourite, position_ms FROM user_data WHERE user_id=? AND item_id=?`, a.UserID, itemID).Scan(&played, &fav, &p)
	if err != nil {
		e.t.Errorf("%s: user data of %s lost: %v", what, itemID, err)
		return
	}
	if played != 1 || fav != 1 || p != pos {
		e.t.Errorf("%s: user data = played %d fav %d pos %d; want 1 1 %d", what, played, fav, p, pos)
	}
}

// integrity fails on any dangling reference, empty container, file without
// an owner, or stray artwork file.
func (e *ttEnv) integrity(what string) {
	e.t.Helper()
	checks := []struct{ name, q string }{
		{"media_files without folder", `SELECT count(*) FROM media_files m WHERE NOT EXISTS (SELECT 1 FROM library_folders f WHERE f.id=m.folder_id)`},
		{"media_files without library", `SELECT count(*) FROM media_files m WHERE NOT EXISTS (SELECT 1 FROM libraries f WHERE f.id=m.library_id)`},
		{"media_files folder/library mismatch", `SELECT count(*) FROM media_files m JOIN library_folders f ON f.id=m.folder_id WHERE f.library_id<>m.library_id`},
		{"media_files with dangling item", `SELECT count(*) FROM media_files m WHERE m.item_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM items i WHERE i.id=m.item_id)`},
		{"media_files in another library than their item", `SELECT count(*) FROM media_files m JOIN items i ON i.id=m.item_id WHERE i.library_id<>m.library_id`},
		{"present files with no item and no probe error", `SELECT count(*) FROM media_files m WHERE m.item_id IS NULL AND m.probe_error IS NULL AND m.missing_since IS NULL`},
		{"items with dangling parent", `SELECT count(*) FROM items i WHERE i.parent_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM items p WHERE p.id=i.parent_id)`},
		{"items with dangling series", `SELECT count(*) FROM items i WHERE i.series_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM items p WHERE p.id=i.series_id)`},
		{"items with parent in another library", `SELECT count(*) FROM items i JOIN items p ON p.id=i.parent_id WHERE p.library_id<>i.library_id`},
		{"episodes whose parent is not a season", `SELECT count(*) FROM items i JOIN items p ON p.id=i.parent_id WHERE i.kind='episode' AND p.kind<>'season'`},
		{"seasons whose parent is not a series", `SELECT count(*) FROM items i JOIN items p ON p.id=i.parent_id WHERE i.kind='season' AND p.kind<>'series'`},
		{"videos whose parent is not a channel", `SELECT count(*) FROM items i JOIN items p ON p.id=i.parent_id WHERE i.kind='video' AND p.kind<>'channel'`},
		{"movies with a parent", `SELECT count(*) FROM items i WHERE i.kind='movie' AND i.parent_id IS NOT NULL`},
		{"extras with a bad parent", `SELECT count(*) FROM items i JOIN items p ON p.id=i.parent_id WHERE i.kind='extra' AND p.kind NOT IN ('movie','series','season')`},
		{"extras without parent", `SELECT count(*) FROM items i WHERE i.kind='extra' AND i.parent_id IS NULL`},
		{"leaf items without a media file", `SELECT count(*) FROM items i WHERE i.kind IN ('movie','episode','video','extra') AND NOT EXISTS (SELECT 1 FROM media_files m WHERE m.item_id=i.id)`},
		{"empty containers", `SELECT count(*) FROM items i WHERE i.kind IN ('series','season','channel') AND NOT EXISTS (SELECT 1 FROM items c WHERE c.parent_id=i.id)`},
		{"subtitles without file", `SELECT count(*) FROM subtitles s WHERE NOT EXISTS (SELECT 1 FROM media_files m WHERE m.id=s.media_file_id)`},
		{"artwork without owner", `SELECT count(*) FROM artwork a WHERE (a.item_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM items i WHERE i.id=a.item_id)) OR (a.person_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM people p WHERE p.id=a.person_id))`},
		{"user_data without item", `SELECT count(*) FROM user_data u WHERE NOT EXISTS (SELECT 1 FROM items i WHERE i.id=u.item_id)`},
		{"item_people dangling", `SELECT count(*) FROM item_people x WHERE NOT EXISTS (SELECT 1 FROM items i WHERE i.id=x.item_id) OR NOT EXISTS (SELECT 1 FROM people p WHERE p.id=x.person_id)`},
		{"item_genres dangling", `SELECT count(*) FROM item_genres x WHERE NOT EXISTS (SELECT 1 FROM items i WHERE i.id=x.item_id) OR NOT EXISTS (SELECT 1 FROM genres p WHERE p.id=x.genre_id)`},
		{"item_studios dangling", `SELECT count(*) FROM item_studios x WHERE NOT EXISTS (SELECT 1 FROM items i WHERE i.id=x.item_id) OR NOT EXISTS (SELECT 1 FROM studios p WHERE p.id=x.studio_id)`},
		{"scan entries without scan", `SELECT count(*) FROM scan_entries x WHERE NOT EXISTS (SELECT 1 FROM scans s WHERE s.id=x.scan_id)`},
		{"duplicate (item,version,part)", `SELECT count(*) FROM (SELECT item_id FROM media_files WHERE item_id IS NOT NULL AND missing_since IS NULL GROUP BY item_id, version_name, part_index HAVING count(*)>1)`},
	}
	for _, c := range checks {
		if n := e.num(c.q); n != 0 {
			e.t.Errorf("%s: integrity: %d x %s", what, n, c.name)
		}
	}
	// The search index holds one document per searchable item and person.
	librarytest.CatchUpSearch(e.t, e.st)
	want := e.num(`SELECT (SELECT count(*) FROM items WHERE kind IN ('movie','series','episode','video','channel')) + (SELECT count(*) FROM people)`)
	if got := e.st.SearchIndex().Feeder().Status().Documents; got != want {
		e.t.Errorf("%s: integrity: search index has %d documents, want %d", what, got, want)
	}
	rows, err := e.d.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		e.t.Fatal(err)
	}
	for rows.Next() {
		e.t.Errorf("%s: foreign_key_check reports a violation", what)
	}
	rows.Close()
	e.artFiles(what)
}

var ttArtName = regexp.MustCompile(`^artwork/([0-9a-f]{2})/([0-9a-f-]{36})-([sml])\.jpg$`)

// artFiles checks the data dir against the artwork table: every row has its
// three files, every file has a row, nothing else is there, tmp is empty.
func (e *ttEnv) artFiles(what string) {
	e.t.Helper()
	have := map[string]bool{}
	_ = filepath.WalkDir(e.data, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(e.data, p)
		rel = filepath.ToSlash(rel)
		have[rel] = true
		if !ttArtName.MatchString(rel) {
			e.t.Errorf("%s: stray file in the data dir: %s", what, rel)
		}
		return nil
	})
	rows, err := e.d.Query(`SELECT id FROM artwork`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			e.t.Fatal(err)
		}
		for _, sz := range []string{"small", "medium", "large"} {
			rel, ok := ArtworkRelPath(id, sz)
			if !ok {
				e.t.Errorf("%s: artwork id %q is not a valid path id", what, id)
				continue
			}
			want[rel] = true
			if !have[rel] {
				e.t.Errorf("%s: artwork row %s lacks file %s", what, id, rel)
			}
		}
	}
	for rel := range have {
		if !want[rel] {
			e.t.Errorf("%s: orphan artwork file %s", what, rel)
		}
	}
}

// snapshot hashes each table's rows (order-independent), skipping the
// scan bookkeeping tables and FTS shadow tables.
func (e *ttEnv) snapshot() map[string]string {
	e.t.Helper()
	out := map[string]string{}
	rows, err := e.d.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT IN ('scans','scan_entries','schema_migrations')`)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		r, err := e.d.Query(`SELECT * FROM ` + n)
		if err != nil {
			e.t.Fatalf("snapshot %s: %v", n, err)
		}
		cols, _ := r.Columns()
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				e.t.Fatal(err)
			}
			lines = append(lines, fmt.Sprint(vals...))
		}
		r.Close()
		sort.Strings(lines)
		h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
		out[n] = fmt.Sprintf("%d:%s", len(lines), hex.EncodeToString(h[:6]))
	}
	return out
}

// waitFor polls cond for up to d.
func ttWaitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
