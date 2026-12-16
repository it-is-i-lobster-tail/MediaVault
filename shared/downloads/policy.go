package downloads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
)

type policyState struct {
	mu       sync.Mutex
	revision string
	cancel   context.CancelFunc
	done     chan struct{}
}

type settingsRequest struct {
	Revision *string                 `json:"revision"`
	Settings audiotranscode.Policies `json:"settings"`
}

// refreshPolicy runs under policy.mu so an older read cannot undo a local save.
func (m *Module) refreshPolicy(ctx context.Context) error {
	var revision, body string
	err := m.app.Read().QueryRowContext(ctx, "SELECT revision,body FROM transcode_policy WHERE id=1").Scan(&revision, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || revision == m.policy.revision {
		return err
	}
	var p audiotranscode.Policies
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		return err
	}
	// A deployment may have reduced its disk ceiling since the last save.
	if !p.Valid(1 << 50) {
		return errors.New("invalid stored transcode policy")
	}
	m.svc.Cache.Configure(p, m.svc.S.CacheMaxBytes)
	m.policy.revision = revision
	return nil
}

func (m *Module) startPolicy() error {
	if err := m.refreshPolicy(context.Background()); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.policy.cancel = cancel
	m.policy.done = make(chan struct{})
	go func() {
		defer close(m.policy.done)
		interval := time.Minute
		if m.svc.Replicated() {
			interval = 10 * time.Second
		}
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				m.policy.mu.Lock()
				if m.svc.Replicated() {
					if err := m.refreshPolicy(ctx); err != nil && ctx.Err() == nil {
						m.app.Log.Warn("transcode_policy_refresh", "error", err)
					}
				}
				m.svc.Cache.Sweep()
				m.policy.mu.Unlock()
			}
		}
	}()
	return nil
}

func (m *Module) adminSettings(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	if _, e := query(r); e != nil {
		return e
	}
	m.policy.mu.Lock()
	defer m.policy.mu.Unlock()
	ctx := r.Context()
	if err := m.refreshPolicy(ctx); err != nil {
		return err
	}
	if r.Method == http.MethodPut {
		// Zero is a valid limit. Reject absent or null numbers, which otherwise silently remove caps.
		missing := audiotranscode.Policy{SourceMiB: -1, FileMiB: -1, MaxMiB: -1, IdleDays: -1}
		req := settingsRequest{Settings: audiotranscode.Policies{SharedMiB: -1, Music: missing, Audiobook: missing, Podcast: missing}}
		if core.DecodeBody(r, &req) != nil || req.Revision == nil || m.svc.S.CacheMaxBytes == 0 || !req.Settings.Valid(m.svc.S.CacheMaxBytes) {
			return core.ErrInvalid
		}
		body, err := json.Marshal(req.Settings)
		if err != nil {
			return err
		}
		revision := core.NewID()
		if err = m.app.Write(ctx, func(tx *sql.Tx) error {
			var result sql.Result
			var err error
			if *req.Revision == "" {
				result, err = tx.ExecContext(ctx, "INSERT INTO transcode_policy(id,revision,body) VALUES(1,?,?) ON CONFLICT(id) DO NOTHING", revision, string(body))
			} else {
				result, err = tx.ExecContext(ctx, "UPDATE transcode_policy SET revision=?,body=? WHERE id=1 AND revision=?", revision, string(body), *req.Revision)
			}
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return core.Problem{Status: 409, Code: "settings_changed"}
			}
			return core.Audit(ctx, tx, core.NewID(), p.AccountID, "transcode-settings", revision)
		}); err != nil {
			return err
		}
		m.svc.Cache.Configure(req.Settings, m.svc.S.CacheMaxBytes)
		m.policy.revision = revision
	}
	core.JSON(w, 200, map[string]any{"revision": m.policy.revision, "settings": m.svc.Cache.Policies(), "ceiling_bytes": m.svc.S.CacheMaxBytes, "usage": m.svc.Cache.Usage()})
	return nil
}

func (m *Module) clearCache(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	if _, e := query(r); e != nil {
		return e
	}
	var req struct {
		Kind string `json:"kind"`
	}
	if err := core.DecodeBody(r, &req); err != nil {
		return err
	}
	if _, ok := audiotranscode.ClassOf(req.Kind); !ok && req.Kind != "all" {
		return core.ErrInvalid
	}
	ctx := r.Context()
	if err := m.app.Write(ctx, func(tx *sql.Tx) error {
		return core.Audit(ctx, tx, core.NewID(), p.AccountID, "clear-transcode-cache", req.Kind)
	}); err != nil {
		return err
	}
	core.JSON(w, 200, map[string]int{"removed": m.svc.Cache.Clear(req.Kind)})
	return nil
}
