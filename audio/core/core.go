package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	_ "modernc.org/sqlite"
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

// DSN builds the SQLite DSN used for every handle (mode rw, ro or rwc).
func DSN(path, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", mode)
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	return u.String()
}

type Enrollment struct {
	URI         string `json:"uri"`
	Fingerprint string `json:"fingerprint"`
	AccountID   string `json:"account_id"`
	Role        string `json:"role"`
}

func migrationSets(mods []Module) []MigrationSet {
	sets := []MigrationSet{{CoreModule, Migrations()}}
	for _, m := range mods {
		sets = append(sets, MigrationSet{m.Name(), m.Migrations()})
	}
	return sets
}

// Initialize creates the database with every migration and the bootstrap operator.
func Initialize(c Config, mods ...Module) error {
	if err := c.Storage.Validate(); err != nil {
		return err
	}
	if c.BootstrapFile == "" {
		return errors.New("bootstrap file required")
	}
	f, e := os.Open(c.BootstrapFile)
	if e != nil {
		return e
	}
	var b Enrollment
	e = Decode(f, &b, 4096)
	f.Close()
	if e != nil {
		return e
	}
	if !IsOperatorURI(b.URI) || !HashPattern.MatchString(b.Fingerprint) || !LabelPattern.MatchString(b.AccountID) || b.Role != "operator" {
		return errors.New("invalid operator enrollment")
	}
	lock, e := acquire(c.StateDir)
	if e != nil {
		return e
	}
	defer lock.Close()
	if c.Storage.PostgreSQL() {
		return initializePostgres(c, b, mods)
	}
	p := filepath.Join(c.StateDir, "neptone.db")
	f, e = os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	f.Close()
	ok := false
	defer func() {
		if !ok {
			for _, s := range []string{"", "-wal", "-shm", "-journal"} {
				_ = os.Remove(p + s)
			}
		}
	}()
	db, e := sql.Open("sqlite", DSN(p, "rw"))
	if e != nil {
		return e
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	sets := migrationSets(mods)
	if e = validateSets(sets); e != nil {
		return e
	}
	// Schema and bootstrap rows commit together; any failure removes the file.
	if e = writeTx(ctx, db, func(tx *sql.Tx) error {
		if e := migrateTx(ctx, tx, sets, func(string, Migration) {}); e != nil {
			return e
		}
		return bootstrap(tx, c, b)
	}); e != nil {
		return e
	}
	ok = true
	return nil
}

func bootstrap(tx *sql.Tx, c Config, b Enrollment) error {
	for lib := range c.Libraries {
		if _, e := tx.Exec("INSERT INTO libraries(id) VALUES(?)", lib); e != nil {
			return e
		}
	}
	if _, e := tx.Exec("INSERT INTO accounts VALUES(?,?)", b.AccountID, b.Role); e != nil {
		return e
	}
	if e := insertDevice(context.Background(), tx, NewID(), b.URI, b.Fingerprint, b.AccountID, "manual"); e != nil {
		return e
	}
	_, e := tx.Exec("INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", NewID(), b.AccountID, "bootstrap", b.AccountID, time.Now().Unix())
	return e
}

// App is the shared core: one writer per process, identity, grants, streaming,
// backups and the module registry.
type App struct {
	C       Config
	Log     *slog.Logger
	Metrics *Metrics

	fenced        <-chan struct{}
	db, rd        *sql.DB
	lock          *os.File
	schema        int
	modules       []Module
	mediaMu       sync.Mutex
	verifiedMedia map[fileStamp]string
	streams       sync.Mutex
	active        map[string]map[uint64]context.CancelFunc
	sid           uint64
	streamCount   int
	scanMu        sync.Mutex
	scanFailure   map[string]string
	backupMu      sync.Mutex
	backupAt      atomic.Int64
	certExpiry    atomic.Int64
	issuerExpiry  atomic.Int64
	trust         atomic.Pointer[transport.ClientTrust]
	certs         atomic.Pointer[[]CertificateInfo]
	seenMu        sync.Mutex
	seen          map[string]time.Time
	routes        atomic.Pointer[[]string]
	front         *front
	syncKey       []byte // authenticates /v1/sync cursors (server_keys "sync_cursor")
}

// Open opens an established database, applies pending migrations after a
// pre-migration snapshot, and opens every module.
func Open(c Config, mods ...Module) (*App, error) {
	return openDatabase(c, false, mods...)
}

var ErrRestoreRequired = errors.New("snapshot requires offline recover-operator -disable-existing before serving")

func openDatabase(c Config, recovery bool, mods ...Module) (*App, error) {
	if err := c.Storage.Validate(); err != nil {
		return nil, err
	}
	if c.BootstrapFile != "" {
		return nil, errors.New("remove bootstrap configuration before serve")
	}
	fr, e := openFront(c.Front)
	if e != nil {
		return nil, e
	}
	if c.Storage.PostgreSQL() {
		a, e := openPostgres(c, recovery, mods)
		if a != nil {
			a.front = fr
		}
		return a, e
	}
	l, e := acquire(c.StateDir)
	if e != nil {
		return nil, e
	}
	p := filepath.Join(c.StateDir, "neptone.db")
	db, e := sql.Open("sqlite", DSN(p, "rw"))
	if e != nil {
		l.Close()
		return nil, e
	}
	a := &App{C: c, Log: slog.Default(), Metrics: NewMetrics(), db: db, lock: l, modules: mods, active: map[string]map[uint64]context.CancelFunc{}, scanFailure: map[string]string{}, seen: map[string]time.Time{}, front: fr}
	fail := func(e error) (*App, error) { a.Close(); return nil, e }
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if !recovery {
		var quarantined bool
		if e := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='neptone_restore_required')").Scan(&quarantined); e != nil {
			return fail(e)
		}
		if quarantined {
			return fail(ErrRestoreRequired)
		}
	}
	sets := migrationSets(mods)
	if e = validateSets(sets); e != nil {
		return fail(e)
	}
	state, e := readMigrationState(ctx, db)
	if e != nil || state.fresh {
		return fail(errors.New("missing or incompatible established database"))
	}
	pending, e := pendingMigrations(state, sets)
	if e != nil {
		return fail(e)
	}
	var mode string
	if e = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); e != nil || mode != "wal" {
		return fail(errors.New("SQLite WAL unavailable"))
	}
	if pending > 0 || state.legacy > 0 {
		// Migrations change only the database, so a module whose files are
		// unreachable (logged, recorded as partial) does not block them.
		if e = a.backup(ctx, true); e != nil {
			return fail(errors.New("required pre-migration snapshot failed"))
		}
		if _, e = Migrate(ctx, db, sets, func(mod string, m Migration) {
			a.Log.Info("schema_migration_applied", "module", mod, "version", m.Version, "name", m.Name)
		}); e != nil {
			return fail(e)
		}
	}
	if e = db.QueryRow("PRAGMA user_version").Scan(&a.schema); e != nil {
		return fail(e)
	}
	if recovery {
		// Only the offline transaction needs this handle. No module may
		// launch workers against a quarantined snapshot.
		return a, nil
	}
	if a.syncKey, e = serverKey(db, "sync_cursor"); e != nil {
		return fail(e)
	}
	for lib, root := range c.Libraries {
		if root == "" && c.Podcasts != nil {
			if _, e = db.Exec("INSERT INTO libraries(id) VALUES(?) ON CONFLICT DO NOTHING", lib); e != nil {
				return fail(e)
			}
		}
		var one int
		if e = db.QueryRow("SELECT 1 FROM libraries WHERE id=?", lib).Scan(&one); e != nil {
			return fail(errors.New("unregistered configured library"))
		}
	}
	a.rd, e = sql.Open("sqlite", DSN(p, "ro"))
	if e != nil {
		return fail(e)
	}
	a.rd.SetMaxOpenConns(4)
	if e = a.rd.Ping(); e != nil {
		return fail(e)
	}
	for _, m := range mods {
		if e = m.Open(a); e != nil {
			return fail(e)
		}
	}
	a.Log.Info("database_opened", "schema", a.schema, "modules", len(mods))
	return a, nil
}

// serverKey returns the persisted 32-byte key name, generating it on first
// use. It lives in the database, so backups and restores keep it.
func serverKey(db *sql.DB, name string) ([]byte, error) {
	k := make([]byte, 32)
	if _, e := rand.Read(k); e != nil {
		return nil, e
	}
	if _, e := db.Exec("INSERT INTO server_keys(name,key,created_ns) VALUES(?,?,?) ON CONFLICT DO NOTHING", name, k, time.Now().UnixNano()); e != nil {
		return nil, e
	}
	var key []byte
	if e := db.QueryRow("SELECT key FROM server_keys WHERE name=?", name).Scan(&key); e != nil {
		return nil, e
	}
	if len(key) != 32 {
		return nil, errors.New("server key " + name + " is malformed")
	}
	return key, nil
}

func (a *App) Close() {
	for i := len(a.modules) - 1; i >= 0; i-- {
		if c, ok := a.modules[i].(Closer); ok {
			_ = c.Close()
		}
	}
	if a.rd != nil {
		_ = a.rd.Close()
	}
	if a.db != nil {
		if !a.C.Storage.PostgreSQL() {
			_, _ = a.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		}
		_ = a.db.Close()
	}
	if a.lock != nil {
		_ = a.lock.Close()
	}
}
func (a *App) SetCertificateExpiry(t time.Time) { a.certExpiry.Store(t.Unix()) }

// SetIssuerExpiry records the online issuing intermediate's notAfter for
// GET /v1/admin/status; the zero time means no intermediate is loaded.
func (a *App) SetIssuerExpiry(t time.Time) {
	if t.IsZero() {
		a.issuerExpiry.Store(0)
		return
	}
	a.issuerExpiry.Store(t.Unix())
}

// Read is the read-only connection pool.
func (a *App) Read() *sql.DB { return a.rd }

// Schema is PRAGMA user_version after migration: the number of applied migrations.
func (a *App) Schema() int { return a.schema }

// Write runs fn in a transaction on this process's writer connection.
func (a *App) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	if !a.C.Storage.ActiveActive {
		return writeTx(ctx, a.db, fn)
	}
	return writeTx(ctx, a.db, func(tx *sql.Tx) error {
		if err := coordinateWrite(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// Audit records an operator or offline action inside a write transaction.
// The console's browser-session tag travels in ctx (see ConsoleSession) and
// is recorded with the row; it is empty for every other caller.
func Audit(ctx context.Context, tx *sql.Tx, id, actor, operation, target string) error {
	_, e := tx.ExecContext(ctx, "INSERT INTO audit(id,actor,operation,target,created,session) VALUES(?,?,?,?,?,?)", id, ConsoleActor(ctx, actor), operation, target, time.Now().Unix(), ConsoleSession(ctx))
	return e
}

// enabled reports whether a module takes part in routing and shared providers.
func enabled(m Module) bool {
	c, ok := m.(Conditional)
	return !ok || c.Enabled()
}

// Import imports the published manifest of a scanned library with the module
// for its configured media kind.
func (a *App) Import(ctx context.Context, lib string) error {
	kinds := a.C.RootKinds(lib)
	if len(kinds) == 0 {
		return errors.New("unknown library")
	}
	unlock, err := a.lockImport(ctx, lib)
	if err != nil {
		return err
	}
	defer unlock()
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

func ApproveRemoval(c Config, library, digest string, mods ...Module) error {
	if c.Storage.ActiveActive {
		return errors.New("offline approval requires exclusive PostgreSQL access")
	}
	if _, ok := c.Libraries[library]; !ok || !HashPattern.MatchString(digest) {
		return errors.New("invalid library or digest")
	}
	a, e := Open(c, mods...)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.Write(context.Background(), func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO removal_approvals VALUES(?,?) ON CONFLICT(library_id) DO UPDATE SET digest=excluded.digest", library, digest); e != nil {
			return e
		}
		_, e := tx.Exec("INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", NewID(), "offline", "approve-removal", library+":"+digest, time.Now().Unix())
		return e
	})
}

// RevETag quotes a revision or digest as a strong entity tag.
func RevETag(v string) string { return strconv.Quote(v) }

func (a *App) Healthy(ctx context.Context) bool {
	if a.IsFenced() || (a.C.Storage.PostgreSQL() && a.db.PingContext(ctx) != nil) {
		return false
	}
	var i int
	if !(a.certExpiry.Load() > time.Now().Unix() && a.rd.QueryRowContext(ctx, "SELECT 1").Scan(&i) == nil &&
		WritableDir(a.C.StateDir) && WritableDir(a.C.BackupDir) && (a.C.PodcastOnly() || ReadableDir(a.C.ExchangeDir))) {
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
func RecoverOperator(c Config, enrollmentPath string, mods ...Module) error {
	f, e := os.Open(enrollmentPath)
	if e != nil {
		return e
	}
	defer f.Close()
	var v Enrollment
	if e = Decode(f, &v, 4096); e != nil {
		return e
	}
	if !IsOperatorURI(v.URI) || !HashPattern.MatchString(v.Fingerprint) || !LabelPattern.MatchString(v.AccountID) || v.Role != "operator" {
		return errors.New("invalid new operator enrollment")
	}
	a, e := openDatabase(c, true, mods...)
	if e != nil {
		return e
	}
	defer a.Close()
	return a.Write(context.Background(), func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO accounts VALUES(?,'operator') ON CONFLICT(id) DO NOTHING", v.AccountID); e != nil {
			return e
		}
		var role string
		if e := tx.QueryRow("SELECT role FROM accounts WHERE id=?", v.AccountID).Scan(&role); e != nil {
			return e
		}
		if role != "operator" {
			return errors.New("recovery account must be an operator")
		}
		if _, e := tx.Exec("UPDATE devices SET active=0"); e != nil {
			return e
		}
		// Unredeemed codes from the restored state are as untrusted as the
		// restored bindings. Pending renewal keys stay recorded on their now
		// inactive devices, so they can never be bound again.
		res, e := tx.Exec("UPDATE enrollments SET state='cancelled' WHERE state IN ('pending','locked')")
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, e := tx.Exec("INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", NewID(), "offline", "restore-cancel-enrollments", strconv.FormatInt(n, 10), time.Now().Unix()); e != nil {
				return e
			}
		}
		if _, e := tx.Exec("UPDATE account_profiles SET disabled=0 WHERE account_id=?", v.AccountID); e != nil {
			return e
		}
		if _, e := tx.Exec("DELETE FROM grants"); e != nil {
			return e
		}
		if e := insertDevice(context.Background(), tx, NewID(), v.URI, v.Fingerprint, v.AccountID, "manual"); e != nil {
			return e
		}
		if _, e = tx.Exec("INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", NewID(), "offline", "restore-disable-devices-and-grants", v.AccountID, time.Now().Unix()); e != nil {
			return e
		}
		// A failed enrollment, audit insert or commit must leave the gate closed.
		_, e = tx.Exec("DROP TABLE IF EXISTS neptone_restore_required")
		return e
	})
}
