// Package downloads is the downloads module: per-device offline downloads of
// any media kind in a chosen profile, the representations routes, the
// ?profile= audio entry point every media module dispatches to (through
// audiocore.ProfileServer) and the transcode operator view. It owns the
// transcode service (media/audiotranscode) and its tables.
package downloads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Module implements audiocore.Module, audiocore.ProfileServer, audiocore.DeviceObserver
// and audiocore.Closer.
type Module struct {
	policy policyState
	app    *audiocore.App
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

func (m *Module) Open(app *audiocore.App) error {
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
	ctx := context.Background()
	svc.Recover(ctx)
	m.resume(ctx)
	return nil
}

// Service exposes the transcode service (for example to music's handler
// through audiocore.App.ServeProfile, or to tests).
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

func (m *Module) Register(r *audiocore.Router) {
	r.Handle("GET", "/music/tracks/{id}/representations", audiocore.Listener, m.trackRepresentations)
	r.Handle("GET", "/episodes/{id}/representations", audiocore.Listener, m.episodeRepresentations)
	r.Handle("GET", "/books/{id}/representations", audiocore.Listener, m.bookRepresentations)
	r.Handle("POST", "/me/downloads", audiocore.Listener, m.app.CheckedReplay(m.create, m.checkReplay))
	r.Handle("GET", "/me/downloads", audiocore.Listener, m.list)
	r.Handle("GET", "/me/downloads/{id}", audiocore.Listener, m.get)
	r.Handle("GET", "/me/downloads/{id}/files/{file}", audiocore.Listener, m.file)
	r.Handle("POST", "/me/downloads/{id}/confirm", audiocore.Listener, m.app.Idempotent(m.confirm))
	r.Handle("DELETE", "/me/downloads/{id}", audiocore.Listener, m.app.Idempotent(m.remove))
	r.Handle("GET", "/admin/transcodes/settings", audiocore.AdminOnly, m.adminSettings)
	r.Handle("PUT", "/admin/transcodes/settings", audiocore.AdminOnly, m.adminSettings)
	r.Handle("POST", "/admin/transcodes/clear", audiocore.AdminOnly, m.clearCache)
	r.Handle("GET", "/admin/transcodes", audiocore.AdminOnly, m.adminTranscodes)
	r.Handle("GET", "/admin/downloads", audiocore.AdminOnly, m.adminDownloads)
}

// DeviceRevoked clears the device's holdings inside the revocation
// transaction and drops their transcode holds.
func (m *Module) DeviceRevoked(ctx context.Context, tx *sql.Tx, device string) error {
	rows, e := tx.QueryContext(ctx, "SELECT f.id FROM download_files f JOIN audio_downloads d ON d.id=f.download_id WHERE d.device=?", device)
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
	if _, e = tx.ExecContext(ctx, "DELETE FROM audio_downloads WHERE device=?", device); e != nil {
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
	audiocore.Module
	audiocore.ProfileServer
	audiocore.DeviceObserver
	audiocore.Closer
	audiocore.TranscodeReporter
	audiocore.HoldingsReporter
} = (*Module)(nil)

// TranscodeSystem reports the transcode service for GET /v1/admin/system.
func (m *Module) TranscodeSystem() audiocore.SystemTranscode { return m.svc.System() }

// CheckAccess releases holds for files whose owner lost download access.
// Recheck at delivery too, since a change can race the insert.
func (m *Module) CheckAccess(ctx context.Context, c access.Change) error {
	query := `SELECT d.account,f.id,f.media_kind,f.item_id FROM download_files f JOIN audio_downloads d ON d.id=f.download_id WHERE f.state NOT IN ('failed','stale')`
	var args []any
	if !c.Everyone {
		if len(c.UserIDs) == 0 {
			return nil
		}
		users, _ := json.Marshal(c.UserIDs) // []string always marshals
		query += " AND d.account IN (SELECT value FROM json_each(?))"
		args = append(args, string(users))
	}
	rows, e := m.app.Read().QueryContext(ctx, query, args...)
	if e != nil {
		return e
	}
	type file struct{ account, id, kind, item string }
	var files []file
	for rows.Next() {
		var f file
		if e = rows.Scan(&f.account, &f.id, &f.kind, &f.item); e != nil {
			rows.Close()
			return e
		}
		files = append(files, f)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	sets := map[string]access.Set{}
	for _, f := range files {
		sc, ok := sets[f.account]
		if !ok {
			sc, e = m.app.Access.For(ctx, f.account, 0)
			if e != nil {
				return e
			}
			sets[f.account] = sc
		}
		p := audiocore.Principal{AccountID: f.account, Scope: sc, Download: true}
		_, e = m.app.ResolveMedia(ctx, p, audiocore.MediaRef{Kind: f.kind, ID: f.item})
		var problem audiocore.Problem
		if errors.Is(e, sql.ErrNoRows) || errors.As(e, &problem) && (problem.Status == 403 || problem.Status == 404) {
			m.stale(ctx, f.id, "access_revoked")
		}
	}
	return nil
}
