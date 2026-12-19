package audiocore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

func Decode(r io.Reader, v any, limit int64) error {
	b, e := io.ReadAll(io.LimitReader(r, limit+1))
	if e != nil {
		return e
	}
	if int64(len(b)) > limit {
		return errors.New("body exceeds limit")
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// NewID returns 128 random bits as 32 lowercase hex characters.
func NewID() string {
	var b [16]byte
	_, e := rand.Read(b[:])
	if e != nil {
		panic(e)
	}
	return hex.EncodeToString(b[:])
}

// ValidID reports whether s has the NewID format.
func ValidID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil
}

// App is what music, audiobooks and podcasts share: the server's database,
// library grants, streaming, manifest imports and the module registry.
// Accounts, devices and sign-in are the server's own (core/auth).
type App struct {
	C       Config
	Log     *slog.Logger
	Metrics *Metrics

	db            *sql.DB
	lock          *os.File
	modules       []Module
	mediaMu       sync.Mutex
	verifiedMedia map[fileStamp]string
	streams       sync.Mutex
	active        map[string]map[uint64]context.CancelFunc
	sid           uint64
	streamCount   int
	scanMu        sync.Mutex
	scanFailure   map[string]string
	routes        atomic.Pointer[[]string]
	syncKey       []byte        // authenticates /v1/sync cursors (server_keys "sync_cursor")
	searchFeeds   []*searchFeed // registered in Open, read-only after it
	searchStarted bool
}

// Open attaches the shared audio state to d, the server's database (already
// migrated by core/db), registers the configured libraries and opens every
// module. The caller keeps ownership of d and closes it after Close.
func Open(c Config, d *sql.DB, mods ...Module) (*App, error) {
	l, e := acquire(c.StateDir)
	if e != nil {
		return nil, e
	}
	a := &App{C: c, Log: slog.Default(), Metrics: NewMetrics(), db: d, lock: l, modules: mods, active: map[string]map[uint64]context.CancelFunc{}, scanFailure: map[string]string{}}
	fail := func(e error) (*App, error) { a.Close(); return nil, e }
	ctx := context.Background()
	if a.syncKey, e = a.serverKey(ctx, "sync_cursor"); e != nil {
		return fail(e)
	}
	if e = a.Write(ctx, func(tx *sql.Tx) error {
		for lib := range c.Libraries {
			if _, e := tx.ExecContext(ctx, "INSERT INTO audio_libraries(id) VALUES(?) ON CONFLICT DO NOTHING", lib); e != nil {
				return e
			}
		}
		return nil
	}); e != nil {
		return fail(e)
	}
	for _, m := range mods {
		if e = m.Open(a); e != nil {
			return fail(e)
		}
	}
	if e = a.startSearch(); e != nil {
		return fail(e)
	}
	return a, nil
}

// serverKey returns the persisted 32-byte key name, generating it on first
// use. It lives in the database, so backups and restores keep it.
func (a *App) serverKey(ctx context.Context, name string) ([]byte, error) {
	k := make([]byte, 32)
	if _, e := rand.Read(k); e != nil {
		return nil, e
	}
	var key []byte
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "INSERT INTO server_keys(name,key,created_ns) VALUES(?,?,?) ON CONFLICT DO NOTHING", name, k, time.Now().UnixNano()); e != nil {
			return e
		}
		return tx.QueryRowContext(ctx, "SELECT key FROM server_keys WHERE name=?", name).Scan(&key)
	})
	if e != nil {
		return nil, e
	}
	if len(key) != 32 {
		return nil, errors.New("server key " + name + " is malformed")
	}
	return key, nil
}

// Close stops the search feeders and closes their indexes, closes the
// modules and releases the state directory; the database stays open for
// its owner.
func (a *App) Close() {
	a.closeSearch()
	for i := len(a.modules) - 1; i >= 0; i-- {
		if c, ok := a.modules[i].(Closer); ok {
			_ = c.Close()
		}
	}
	if a.lock != nil {
		_ = a.lock.Close()
	}
}

// Read is the database for reads outside a transaction.
func (a *App) Read() *sql.DB { return a.db }

// ReadTx begins a read-only transaction whose statements all see one
// state of the database: a page and the cursor read beside it belong
// together. SQLite's read transactions are snapshots already; PostgreSQL
// needs REPEATABLE READ for it.
func (a *App) ReadTx(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if db.DialectOf(a.db) == db.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return a.db.BeginTx(ctx, opts)
}

// Write runs fn in the server's one write transaction at a time (db.Tx):
// never call Write, or anything that writes, inside fn.
func (a *App) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	return db.Tx(ctx, a.db, fn)
}

// Audit records an admin or offline action inside a write transaction.
func Audit(ctx context.Context, tx *sql.Tx, id, actor, operation, target string) error {
	_, e := tx.ExecContext(ctx, "INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", id, actor, operation, target, time.Now().Unix())
	return e
}

// enabled reports whether a module takes part in routing and shared providers.
func enabled(m Module) bool {
	c, ok := m.(Conditional)
	return !ok || c.Enabled()
}

// kindServices are the edge services of the media kinds, which are also
// the names of their modules.
var kindServices = map[string]edge.Service{KindAudiobook: edge.Audiobooks, KindMusic: edge.Music, KindPodcast: edge.Podcasts}

// kindOn reports whether the request of ctx may see media kind k (or the
// module of that name): always directly; through the edge unless the
// edge's policy switches its service off. A name that is no media kind
// (downloads) spans them and is on.
func kindOn(ctx context.Context, k string) bool {
	sv, ok := kindServices[k]
	return !ok || edge.ServiceAvailable(ctx, sv)
}

// serves reports whether m takes part in the request of ctx. A module
// whose service is off at the edge is, for a request through the edge,
// exactly a module that is not enabled: its routes are 404 and the
// shared routes leave it out before anything is counted, paged or put in
// a cursor (architecture 18.10).
func serves(ctx context.Context, m Module) bool {
	return enabled(m) && kindOn(ctx, m.Name())
}

// Import imports the published manifest of a scanned library with the module
// for its configured media kind.
func (a *App) Import(ctx context.Context, lib string) error {
	kinds := a.C.RootKinds(lib)
	if len(kinds) == 0 {
		return errors.New("unknown library")
	}
	var errs []error
	missing := 0
	for _, kind := range kinds {
		e := a.importKind(ctx, lib, kind)
		if errors.Is(e, os.ErrNotExist) {
			missing++
		} else if e != nil {
			errs = append(errs, e)
		}
	}
	if len(errs) == 0 && missing == len(kinds) {
		return os.ErrNotExist
	}
	return errors.Join(errs...)
}

// importKind imports one scan root of a library (a mixed library has an
// audiobook and a music root, each with its own manifest).
func (a *App) importKind(ctx context.Context, lib, kind string) error {
	for _, m := range a.modules {
		if s, ok := m.(ScanImporter); ok && enabled(m) && s.MediaKind() == kind {
			return s.ImportLibrary(ctx, lib)
		}
	}
	return a.TrackScan(a.C.ScanKey(lib, kind), func(status *string) error {
		*status = "media_kind_unsupported"
		return errors.New("no importer for library media kind")
	})
}

// Ingest runs every enabled module's periodic ingestion.
func (a *App) Ingest(ctx context.Context) error {
	var errs []error
	for _, m := range a.modules {
		if i, ok := m.(Ingester); ok && enabled(m) {
			errs = append(errs, i.Ingest(ctx))
		}
	}
	return errors.Join(errs...)
}

// TrackScan serializes manifest imports and records the scan failure code
// shown by GET /v1/admin/scans. fn sets *status before each stage that can
// fail; a missing manifest (os.ErrNotExist) is not a failure.
func (a *App) TrackScan(lib string, fn func(status *string) error) (err error) {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	status := "manifest_rejected"
	defer func() {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			a.scanFailure[lib] = status
		} else if err == nil {
			delete(a.scanFailure, lib)
		}
	}()
	return fn(&status)
}

// ApproveRemoval records the manifest digest an admin accepts although it
// removes much of a library.
func (a *App) ApproveRemoval(ctx context.Context, library, digest string) error {
	if _, ok := a.C.Libraries[library]; !ok || !HashPattern.MatchString(digest) {
		return errors.New("invalid library or digest")
	}
	return a.Write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, "INSERT INTO removal_approvals VALUES(?,?) ON CONFLICT(library_id) DO UPDATE SET digest=excluded.digest", library, digest); e != nil {
			return e
		}
		return Audit(ctx, tx, NewID(), "offline", "approve-removal", library+":"+digest)
	})
}

// RevETag quotes a revision or digest as a strong entity tag.
func RevETag(v string) string { return strconv.Quote(v) }

func (a *App) Healthy(ctx context.Context) bool {
	var i int
	if !(a.db.QueryRowContext(ctx, "SELECT 1").Scan(&i) == nil &&
		WritableDir(a.C.StateDir) && (a.C.PodcastOnly() || ReadableDir(a.C.ExchangeDir))) {
		return false
	}
	for _, m := range a.modules {
		if h, ok := m.(HealthChecker); ok && !h.Healthy(ctx) {
			return false
		}
	}
	return true
}
func ReadableDir(path string) bool {
	f, e := os.Open(path)
	if e != nil {
		return false
	}
	defer f.Close()
	st, e := f.Stat()
	return e == nil && st.IsDir()
}
func WritableDir(path string) bool {
	f, e := os.CreateTemp(path, ".health-")
	if e != nil {
		return false
	}
	name := f.Name()
	return errors.Join(f.Close(), os.Remove(name)) == nil
}

// RecoverOperator is an explicitly offline fail-closed recovery path when the
// independent grant/revocation audit is incomplete. Do not use it for rotation.
