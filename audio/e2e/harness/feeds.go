//go:build neptone_system

package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FeedHost is the publisher host name the strict origin uses; its server
// certificate carries exactly this DNS name.
const FeedHost = "feeds.systest.test"

// FeedRoute is one path served by feedhost (e2e/cmd/feedhost).
type FeedRoute struct {
	File          string            `json:"file,omitempty"`   // relative to E2E_FEEDS/files
	Body          string            `json:"body,omitempty"`   // literal body instead of File
	Type          string            `json:"type,omitempty"`   // Content-Type
	Status        int               `json:"status,omitempty"` // default 200
	Redirect      string            `json:"redirect,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	HeaderDelayMS int               `json:"header_delay_ms,omitempty"` // before the status line
	BodyDelayMS   int               `json:"body_delay_ms,omitempty"`   // between chunks
	Chunk         int               `json:"chunk,omitempty"`           // bytes per chunk (with BodyDelayMS)
	PadBytes      int64             `json:"pad_bytes,omitempty"`       // append this many spaces (oversize)
	ETag          string            `json:"etag,omitempty"`
}

// FeedRequest is one request feedhost saw.
type FeedRequest struct {
	TimeMS   int64             `json:"t"`
	Listener string            `json:"listener"`
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Client   string            `json:"client"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
}

var feedMu sync.Mutex

// SetFeedRoutes adds routes to feedhost's route table. Every call writes a
// new file under E2E_FEEDS/routes.d (feedhost merges them in name order,
// later files win). Files are never rewritten in place: the VM's view of a
// bind-mounted file rewritten on the host can keep the old size for a
// moment and read torn.
func (h *H) SetFeedRoutes(routes map[string]FeedRoute) {
	h.T.Helper()
	feedMu.Lock()
	defer feedMu.Unlock()
	b, _ := json.MarshalIndent(map[string]any{"routes": routes}, "", "  ")
	dir := filepath.Join(h.Env.Feeds, "routes.d")
	_ = os.MkdirAll(dir, 0o755)
	writeAtomic(h.T, filepath.Join(dir, fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), Unique(h.ID))), b)
}

// PutFeedFile writes a file feedhost can serve (E2E_FEEDS/files/rel). Use
// a new rel for changed content (see SetFeedRoutes).
func (h *H) PutFeedFile(rel string, b []byte) {
	h.T.Helper()
	p := filepath.Join(h.Env.Feeds, "files", filepath.FromSlash(rel))
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	writeAtomic(h.T, p, b)
}

func writeAtomic(t interface{ Fatal(...any) }, p string, b []byte) {
	tmp := p + ".tmp"
	if e := os.WriteFile(tmp, b, 0o644); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(tmp, p); e != nil {
		t.Fatal(e)
	}
}

// FeedRequests returns the requests feedhost logged since t whose path has
// the given prefix.
func (h *H) FeedRequests(since time.Time, prefix string) []FeedRequest {
	f, e := os.Open(filepath.Join(h.Env.Feeds, "requests.jsonl"))
	if e != nil {
		return nil
	}
	defer f.Close()
	var out []FeedRequest
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r FeedRequest
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		if r.TimeMS >= since.UnixMilli() && strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

// FeedhostIP is feedhost's address on the stack network.
func (h *H) FeedhostIP() string {
	h.T.Helper()
	out, e := Docker(context.Background(), "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", h.Env.Container("feedhost"))
	if e != nil {
		h.T.Fatalf("feedhost address: %v %s", e, out)
	}
	ip := strings.Fields(out)
	if len(ip) == 0 {
		h.T.Fatal("feedhost has no address")
	}
	return ip[0]
}

// Registry is the collector registry (internal/podfeed Registry).
type Registry struct {
	Version int              `json:"version"`
	Origins []map[string]any `json:"origins"`
	Sources []map[string]any `json:"sources"`
	// KeepSchedule leaves the sources' checkpoint schedule alone. By default
	// Collect clears next/paused first so every listed source is attempted
	// now (an operator reset of the private checkpoint; a successful run
	// otherwise schedules the next attempt about an hour later).
	KeepSchedule bool `json:"-"`
	// SkipIndexer does not run the podcast indexer after the collector.
	SkipIndexer bool `json:"-"`
}

// StrictOrigin is the feedhost origin entry for strict sources.
func (h *H) StrictOrigin(id string, port int, prefixes ...string) map[string]any {
	if len(prefixes) == 0 {
		prefixes = []string{"/" + id + "/"}
	}
	return map[string]any{
		"id": id, "host": FeedHost, "port": port, "ips": []string{h.FeedhostIP()}, "prefixes": prefixes,
		"cert": "/config/creds/collector-cert.pem", "key": "/config/creds/collector-key.pem",
		"own_ca": "/config/creds/collector-ca.pem", "peer_ca": "/config/creds/publisher-ca.pem",
		"qualified_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "allow_private": true,
	}
}

// CollectResult is one collector run.
type CollectResult struct {
	Output   string
	ExitCode int
	Report   []M // collector .run-report.json fetch records
	Indexer  string
	// Started and Finished bound the collector container's run; no other
	// collector runs in between (PodcastMu).
	Started, Finished time.Time
}

// Fetches returns the run-report records of one source.
func (r CollectResult) Fetches(source string) []M {
	var out []M
	for _, m := range r.Report {
		if m.S("source") == source {
			out = append(out, m)
		}
	}
	return out
}

// Collect writes the registry, runs the online collector once, then the
// podcast indexer (with the requests volume), under the podcast lock.
func (h *H) Collect(reg Registry) CollectResult {
	h.T.Helper()
	h.PodcastMu.Lock()
	defer h.PodcastMu.Unlock()
	if reg.Version == 0 {
		reg.Version = 1
	}
	if reg.Origins == nil {
		reg.Origins = []map[string]any{}
	}
	b, _ := json.MarshalIndent(reg, "", "  ")
	// A new file per run: the VM's view of a bind-mounted file rewritten on
	// the host can keep the old size for a moment and read torn.
	name := "registry-" + Unique(h.ID) + ".json"
	writeAtomic(h.T, filepath.Join(h.Env.Collector, name), b)
	defer os.Remove(filepath.Join(h.Env.Collector, name))
	h.WriteArtifact("registry.json", b)
	if !reg.KeepSchedule {
		var ids []string
		for _, src := range reg.Sources {
			if id, _ := src["id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
		h.resetCollectorSchedule(ids...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	started := time.Now()
	out, e := h.Compose(ctx, "--profile", "tools", "run", "--rm", "--no-deps", "-T", "podcast-collector",
		"-registry", "/config/"+name, "-staging", "/staging", "-state", "/collector-state", "-requests", "/requests")
	res := CollectResult{Output: out, Started: started, Finished: time.Now()}
	if e != nil {
		res.ExitCode = 1
	}
	h.WriteArtifact("collector-"+time.Now().Format("150405.000")+".log", []byte(out))
	if raw, e := h.ReadVolumeFile("collector-state", ".run-report.json"); e == nil {
		h.WriteArtifact("run-report-"+time.Now().Format("150405.000")+".json", raw)
		var rep struct {
			Fetches []map[string]any `json:"fetches"`
		}
		if json.Unmarshal(raw, &rep) == nil {
			for _, m := range rep.Fetches {
				res.Report = append(res.Report, M(m))
			}
		}
	}
	if !reg.SkipIndexer {
		res.Indexer = h.MustCompose(3*time.Minute, "run", "--rm", "--no-deps", "-T", "podcast-indexer")
	}
	return res
}
