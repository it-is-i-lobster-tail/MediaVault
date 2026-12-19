package audiocore

import "net/http"

// me tells an app what this server offers its account: the audio libraries
// it may read and the server's limits and capabilities. Who the caller is
// (name, sign-in methods, devices) is the account directory's /core/v1/me.
func (a *App) me(w http.ResponseWriter, r *http.Request, p Principal) error {
	w.Header().Set("X-MediaVault-Durable-Creates", "1")
	libraries, e := a.libraryList(r, p)
	if e != nil {
		return e
	}
	features := []string{}
	for _, m := range a.modules {
		if serves(r.Context(), m) {
			features = append(features, m.Name())
		}
	}
	var transcoding *Transcoding
	if t, ok := a.Transcoding(); ok {
		features = append(features, "transcoding")
		if t.LiveStreaming {
			features = append(features, "live_transcoding")
		}
		transcoding = &t
	}
	JSON(w, 200, map[string]any{
		"account_id": p.AccountID,
		"device_id":  p.DeviceID,
		"admin":      p.Admin,
		"libraries":  libraries,
		// The core limits each device's request rate and concurrent streams
		// and every JSON request body.
		"limits":      map[string]int{"requests_per_minute": 600, "streams_per_device": 4, "max_request_body_bytes": 16 << 10},
		"features":    features,
		"transcoding": transcoding,
	})
	return nil
}

func (a *App) libraryList(r *http.Request, p Principal) ([]map[string]any, error) {
	libs, _ := p.Scope.View.Args()
	rows, e := a.db.QueryContext(r.Context(), "SELECT id,name,kind FROM libraries WHERE id IN (SELECT value FROM json_each(?)) AND kind IN ('music','audiobooks','podcasts') ORDER BY id", libs)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name, kind string
		if e = rows.Scan(&id, &name, &kind); e != nil {
			return nil, e
		}
		if kindOn(r.Context(), mediaKinds[kind]) {
			out = append(out, map[string]any{"id": id, "name": name, "kind": kind, "can_download": p.CanDownload(id, "")})
		}
	}
	return out, rows.Err()
}
