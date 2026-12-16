// Package downloads is the downloads module: per-device offline downloads of
// any media kind in a chosen profile, the representations routes, the
// ?profile= audio entry point every media module dispatches to (through
// core.ProfileServer) and the transcode operator view. It owns the
// transcode service (internal/transcode) and its tables.
package downloads

import (
	"context"
	"database/sql"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
)

const schema = `
CREATE TABLE downloads(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES accounts,device TEXT NOT NULL REFERENCES devices,kind TEXT NOT NULL,item_id TEXT NOT NULL,
 profile TEXT NOT NULL,state TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX downloads_by_device ON downloads(device,kind,item_id,profile);
CREATE INDEX downloads_by_account ON downloads(account,created_ns);
CREATE TABLE download_files(id TEXT PRIMARY KEY,download_id TEXT NOT NULL REFERENCES downloads ON DELETE CASCADE,ordinal INTEGER NOT NULL,kind TEXT NOT NULL,
 media_kind TEXT NOT NULL,item_id TEXT NOT NULL,library_id TEXT NOT NULL,source_digest TEXT NOT NULL,profile TEXT NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,
 mime TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,estimated_bytes INTEGER NOT NULL,cache_key TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('queued','transcoding','ready','failed','stale')),failure_code TEXT NOT NULL DEFAULT '',bytes INTEGER NOT NULL DEFAULT 0,
 sha256 TEXT NOT NULL DEFAULT '',confirmed_ns INTEGER NOT NULL DEFAULT 0,UNIQUE(download_id,ordinal));
CREATE INDEX download_files_by_key ON download_files(cache_key);
`

// Module implements core.Module, core.ProfileServer, core.DeviceObserver
// and core.Closer.
type Module struct {
	policy policyState
	app    *core.App
	svc    *audiotranscode.Service
	// newRunner overrides the FFmpeg runner (tests).
	newRunner func() audiotranscode.Runner

	mu      sync.Mutex
	holds   map[string]func() // file id -> transcode hold of a pending file
	pins    map[string]string // file id -> cache key pinned while ready and unconfirmed
	changed chan struct{}     // closed and replaced on every state change
}

func New() *Module { return &Module{} }

// NewWithRunner builds the module with a substitute transcode runner.
func NewWithRunner(f func() audiotranscode.Runner) *Module { return &Module{newRunner: f} }

func (m *Module) Name() string { return "downloads" }

func (m *Module) Migrations() []core.Migration {
	return []core.Migration{{Version: 1, Name: "baseline", SQL: audiotranscode.SchemaSQL + schema},
		{Version: 2, Name: "episode edition", SQL: "ALTER TABLE download_files ADD COLUMN edition_id TEXT NOT NULL DEFAULT '';"},
		{Version: 3, Name: "transcode policy", SQL: "CREATE TABLE transcode_policy(id INTEGER PRIMARY KEY CHECK(id=1),revision TEXT NOT NULL,body TEXT NOT NULL);"}}
}

func (m *Module) Open(app *core.App) error {
	m.app = app
	m.holds, m.pins, m.changed = map[string]func(){}, map[string]string{}, make(chan struct{})
	if app.C.Transcode == nil {
		m.svc = audiotranscode.NewDisabled(app)
		return nil
	}
	var run audiotranscode.Runner
	if m.newRunner != nil {
		run = m.newRunner()
	}
	svc, e := audiotranscode.New(app, audiotranscode.SettingsFrom(app.C.Transcode), run)
	if e != nil {
		return e
	}
	m.svc = svc
	svc.OnChange(m.jobChanged)
	if err := m.startPolicy(); err != nil {
		svc.Close()
		return err
	}
	// Each replica has a private cache. Reconcile pending download_files on
	// access instead of replaying the entire cluster backlog on every boot.
	if app.C.Storage.ActiveActive {
		return nil
	}
	ctx := context.Background()
	svc.Recover(ctx)
	m.resume(ctx)
	return nil
}

// Service exposes the transcode service (for example to music's handler
// through core.App.ServeProfile, or to tests).
func (m *Module) Service() *audiotranscode.Service { return m.svc }

func (m *Module) Close() error {
	if m.policy.cancel != nil {
		m.policy.cancel()
		<-m.policy.done
	}
	if m.svc != nil {
		m.svc.Close()
	}
	return nil
}

func (m *Module) Register(r *core.Router) {
	r.Handle("GET", "/music/tracks/{id}/representations", core.Listener, m.trackRepresentations)
	r.Handle("GET", "/episodes/{id}/representations", core.Listener, m.episodeRepresentations)
	r.Handle("GET", "/books/{id}/representations", core.Listener, m.bookRepresentations)
	r.Handle("POST", "/me/downloads", core.Listener, m.app.Idempotent(m.create))
	r.Handle("GET", "/me/downloads", core.Listener, m.list)
	r.Handle("GET", "/me/downloads/{id}", core.Listener, m.get)
	r.Handle("GET", "/me/downloads/{id}/files/{file}", core.Listener, m.file)
	r.Handle("POST", "/me/downloads/{id}/confirm", core.Listener, m.app.Idempotent(m.confirm))
	r.Handle("DELETE", "/me/downloads/{id}", core.Listener, m.app.Idempotent(m.remove))
	r.Handle("GET", "/admin/transcodes/settings", core.AdminOnly, m.adminSettings)
	r.Handle("PUT", "/admin/transcodes/settings", core.AdminOnly, m.adminSettings)
	r.Handle("POST", "/admin/transcodes/clear", core.AdminOnly, m.clearCache)
	r.Handle("GET", "/admin/transcodes", core.AdminOnly, m.adminTranscodes)
	r.Handle("GET", "/admin/downloads", core.AdminOnly, m.adminDownloads)
}

// DeviceRevoked clears the device's holdings inside the revocation
// transaction and drops their transcode holds.
func (m *Module) DeviceRevoked(ctx context.Context, tx *sql.Tx, device string) error {
	rows, e := tx.QueryContext(ctx, "SELECT f.id FROM download_files f JOIN downloads d ON d.id=f.download_id WHERE d.device=?", device)
	if e != nil {
		return e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM downloads WHERE device=?", device); e != nil {
		return e
	}
	// Holds are released after this transaction (releasing writes to the
	// database); if it rolls back, the next read of a surviving download
	// takes them again.
	if len(ids) > 0 {
		go func() {
			for _, id := range ids {
				m.forgetFile(id)
			}
			m.broadcast()
		}()
	}
	if len(ids) > 0 {
		m.app.Metrics.Counter("download_files_revoked").Add(uint64(len(ids)))
	}
	return nil
}

var _ interface {
	core.Module
	core.ProfileServer
	core.DeviceObserver
	core.Closer
	core.TranscodeReporter
	core.HoldingsReporter
} = (*Module)(nil)

// TranscodeSystem reports the transcode service for GET /v1/admin/system.
func (m *Module) TranscodeSystem() core.SystemTranscode { return m.svc.System() }
