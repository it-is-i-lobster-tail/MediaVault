package core

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"time"
)

// Version is the server release; it matches info.version of api/neptone.yaml.
const Version = "0.3.0"

// Revision is the source revision, set at build time with
// -ldflags "-X neptone/internal/core.Revision=<rev>"; when empty the Go
// build information is consulted.
var Revision string

// Build describes the running binary.
func Build() (revision, built string, modified bool) {
	revision = Revision
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if revision == "" {
					revision = s.Value
				}
			case "vcs.time":
				built = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
	}
	if revision == "" {
		revision = "unknown"
	}
	return
}

// MediaCount is one library's count of one kind of media item.
type MediaCount struct {
	Library string `json:"-"`
	Kind    string `json:"kind"`
	Count   int64  `json:"count"`
}

// MediaCounter is an optional Module interface: per-library item counts for
// GET /v1/admin/system.
type MediaCounter interface {
	MediaCounts(ctx context.Context, rd *sql.DB) ([]MediaCount, error)
}

// SystemTranscode describes the transcode service for GET /v1/admin/system.
type SystemTranscode struct {
	Enabled              bool   `json:"enabled"`
	Available            bool   `json:"available"`
	FFmpegVersion        string `json:"ffmpeg_version"`
	Codec                string `json:"codec"`
	Lossless             string `json:"lossless"`
	Workers              int    `json:"workers"`
	LiveStreams          int    `json:"live_streams"`
	UncachedOriginalOnly bool   `json:"uncached_original_only"`
	CacheUsedBytes       int64  `json:"cache_used_bytes"`
	CacheLimitBytes      int64  `json:"cache_limit_bytes"`
	CacheEntries         int64  `json:"cache_entries"`
	CacheFreeBytes       int64  `json:"cache_free_bytes"`
}

// SystemTranscodeReporter is an optional Module interface for GET /v1/admin/system.
type SystemTranscodeReporter interface {
	TranscodeSystem() SystemTranscode
}

// CountRows runs a "SELECT library, count(*) ... GROUP BY library" query and
// labels the rows with kind (a helper for MediaCounter implementations).
func CountRows(ctx context.Context, rd *sql.DB, kind, query string) ([]MediaCount, error) {
	rows, e := rd.QueryContext(ctx, query)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []MediaCount
	for rows.Next() {
		v := MediaCount{Kind: kind}
		if e = rows.Scan(&v.Library, &v.Count); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func fileSize(p string) int64 {
	if s, e := os.Stat(p); e == nil {
		return s.Size()
	}
	return 0
}

// system reports version, runtime, cache and library state and a
// configuration summary. It never returns key material or
// secrets: only paths, addresses, limits and counts.
func (a *App) system(w http.ResponseWriter, r *http.Request, p Principal) error {
	if _, e := StrictQuery(r.URL.RawQuery); e != nil {
		return e
	}
	ctx, now := r.Context(), time.Now()
	rev, built, modified := Build()
	started := a.Metrics.started
	server := map[string]any{"version": Version, "revision": rev, "build_time": built, "modified": modified,
		"go_version": runtime.Version(), "platform": runtime.GOOS + "/" + runtime.GOARCH,
		"started_at": started.UTC().Format(time.RFC3339), "uptime_seconds": int64(now.Sub(started).Seconds())}

	type library struct {
		ID     string       `json:"id"`
		Kinds  []string     `json:"kinds"`
		Roots  []string     `json:"roots"`
		Counts []MediaCount `json:"counts"`
	}
	libs := map[string]*library{}
	get := func(id string) *library {
		if libs[id] == nil {
			libs[id] = &library{ID: id, Kinds: []string{}, Roots: []string{}, Counts: []MediaCount{}}
		}
		return libs[id]
	}
	rows, e := a.db.QueryContext(ctx, "SELECT id FROM audio_libraries")
	if e != nil {
		return e
	}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		get(id)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	for id := range a.C.Libraries {
		l := get(id)
		for _, k := range a.C.RootKinds(id) {
			l.Kinds = append(l.Kinds, k)
			l.Roots = append(l.Roots, a.C.LibraryRoot(id, k))
		}
	}
	var transcode *SystemTranscode
	for _, m := range a.modules {
		if !enabled(m) {
			continue
		}
		if c, ok := m.(MediaCounter); ok {
			counts, e := c.MediaCounts(ctx, a.db)
			if e != nil {
				return e
			}
			for _, v := range counts {
				l := get(v.Library)
				l.Counts = append(l.Counts, v)
			}
		}
		if t, ok := m.(SystemTranscodeReporter); ok && transcode == nil {
			v := t.TranscodeSystem()
			transcode = &v
		}
	}
	libraries := []*library{}
	for _, l := range libs {
		sort.Slice(l.Counts, func(i, j int) bool { return l.Counts[i].Kind < l.Counts[j].Kind })
		libraries = append(libraries, l)
	}
	sort.Slice(libraries, func(i, j int) bool { return libraries[i].ID < libraries[j].ID })

	var podcasts any
	if a.C.Podcasts != nil {
		podcasts = map[string]any{"sources": len(a.C.Podcasts.Sources), "max_bytes": a.C.Podcasts.MaxBytes}
	}
	config := map[string]any{"state_dir": a.C.StateDir, "exchange_dir": a.C.ExchangeDir, "scratch_dir": a.C.ScratchDir, "podcasts": podcasts}

	JSON(w, 200, map[string]any{"generated_at": now.Unix(), "server": server, "transcode": transcode,
		"libraries": libraries, "config": config})
	return nil
}
