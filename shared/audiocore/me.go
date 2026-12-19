package audiocore

import "net/http"

// me tells an app what this server offers its account: the audio libraries
// it may read and the server's limits and capabilities. Who the caller is
// (name, sign-in methods, devices) is the account directory's /core/v1/me.
func (a *App) me(w http.ResponseWriter, r *http.Request, p Principal) error {
	w.Header().Set("X-MediaVault-Durable-Creates", "1")
	rows, e := a.db.QueryContext(r.Context(), "SELECT library_id FROM grants WHERE account_id=? ORDER BY library_id", p.AccountID)
	if e != nil {
		return e
	}
	defer rows.Close()
	type grant struct {
		LibraryID  string   `json:"library_id"`
		MediaKinds []string `json:"media_kinds"`
	}
	grants := []grant{}
	for rows.Next() {
		var lib string
		if e = rows.Scan(&lib); e != nil {
			return e
		}
		if media, ok := a.visibleMedia(r.Context(), lib); ok {
			grants = append(grants, grant{lib, media})
		}
	}
	if e = rows.Err(); e != nil {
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
		"grants":     grants,
		// The core limits each device's request rate and concurrent streams
		// and every JSON request body.
		"limits":      map[string]int{"requests_per_minute": 600, "streams_per_device": 4, "max_request_body_bytes": 16 << 10},
		"features":    features,
		"transcoding": transcoding,
	})
	return nil
}
