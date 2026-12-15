package core

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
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

// system reports version, runtime, database, cache, library and backup
// state and a configuration summary. It never returns key material or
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

	var pages, size, free int64
	if a.C.Storage.PostgreSQL() {
		size = 1
		if e := a.rd.QueryRowContext(ctx, "SELECT pg_database_size(current_database())").Scan(&pages); e != nil {
			return e
		}
	} else if e := a.rd.QueryRowContext(ctx, "SELECT page_count, page_size, (SELECT freelist_count FROM pragma_freelist_count) FROM pragma_page_count, pragma_page_size").Scan(&pages, &size, &free); e != nil {
		return e
	}
	dbPath := filepath.Join(a.C.StateDir, "neptone.db")
	type migration struct {
		Module    string `json:"module"`
		Version   int    `json:"version"`
		Name      string `json:"name"`
		AppliedAt string `json:"applied_at"`
	}
	ledger := []migration{}
	rows, e := a.rd.QueryContext(ctx, "SELECT module,version,name,applied_ns FROM schema_migrations ORDER BY applied_ns, module, version")
	if e != nil {
		return e
	}
	for rows.Next() {
		var m migration
		var ns int64
		if e = rows.Scan(&m.Module, &m.Version, &m.Name, &ns); e != nil {
			rows.Close()
			return e
		}
		m.AppliedAt = time.Unix(0, ns).UTC().Format(time.RFC3339)
		ledger = append(ledger, m)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	database := map[string]any{"schema": a.schema, "size_bytes": pages * size, "free_bytes": free * size,
		"wal_bytes": fileSize(dbPath + "-wal"), "state_free_bytes": FreeBytes(a.C.StateDir), "migrations": ledger}

	if a.C.Storage.PostgreSQL() {
		database["wal_bytes"] = int64(0)
	}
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
	rows, e = a.rd.QueryContext(ctx, "SELECT id FROM libraries")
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
			counts, e := c.MediaCounts(ctx, a.rd)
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

	var last, age any
	if at := a.backupAt.Load(); at > 0 {
		last, age = time.Unix(at, 0).UTC().Format(time.RFC3339), now.Unix()-at
	}
	backup := map[string]any{"last_backup_at": last, "age_seconds": age, "interval_seconds": a.C.BackupIntervalSeconds, "free_bytes": FreeBytes(a.C.BackupDir)}

	var enroll, podcasts any
	if a.C.Enrollment != nil {
		es := a.C.EnrollmentSettings()
		enroll = map[string]any{"listen": es.Listen, "enroll_address": es.EnrollAddress, "api_address": es.APIAddress}
	}
	if a.C.Podcasts != nil {
		podcasts = map[string]any{"sources": len(a.C.Podcasts.Sources), "max_bytes": a.C.Podcasts.MaxBytes}
	}
	config := map[string]any{"listen": a.C.Listen, "server_name": a.C.ServerName, "state_dir": a.C.StateDir, "backup_dir": a.C.BackupDir,
		"exchange_dir": a.C.ExchangeDir, "scratch_dir": a.C.ScratchDir, "tls_dir": a.C.TLSDir, "max_connections": a.C.MaxConnections,
		"max_new_connections_per_second": a.C.MaxNewConnectionsPerSecond, "enrollment": enroll, "podcasts": podcasts}

	JSON(w, 200, map[string]any{"generated_at": now.Unix(), "server": server, "database": database, "transcode": transcode,
		"libraries": libraries, "backup": backup, "config": config})
	return nil
}
