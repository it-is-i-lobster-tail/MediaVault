package podfeed

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Source acquisition modes.
const (
	ModeStrict = "strict" // qualified ML-DSA/mTLS publisher via registry origins (default)
	ModePublic = "public" // ordinary public HTTPS host, no credentials
	ModeBundle = "bundle" // supplied as offline bundles; the collector never fetches it
)

func (s Source) mode() string {
	if s.Mode == "" {
		return ModeStrict
	}
	return s.Mode
}

// sourceFetcher is the network side of acquire for one source.
type sourceFetcher interface {
	getFeed(ctx context.Context, u *url.URL, etag, modified string) (*http.Response, error)
	mediaAllowed(u *url.URL) bool
	getMedia(ctx context.Context, u *url.URL) (*http.Response, error)
	artworkEnabled() bool
	getArtwork(ctx context.Context, u *url.URL) (*http.Response, error)
}

// strictFetcher keeps the original qualified-publisher behaviour unchanged.
type strictFetcher struct {
	src     Source
	origins map[string]*endpoint
	report  *runReport
}

func (s strictFetcher) record(kind fetchKind, u *url.URL, resp *http.Response, e error) {
	r := fetchRecord{Source: s.src.ID, Kind: string(kind), Started: time.Now().Unix()}
	if u != nil {
		r.Host = u.Hostname()
	}
	if resp != nil {
		r.Status, r.Declared = resp.StatusCode, resp.ContentLength
		if resp.TLS != nil {
			r.TLSVersion, r.Group = tls.VersionName(resp.TLS.Version), resp.TLS.CurveID.String()
		}
	}
	if e != nil {
		r.Error = e.Error()
	}
	s.report.add(r)
}

func (s strictFetcher) getFeed(ctx context.Context, u *url.URL, etag, modified string) (*http.Response, error) {
	o := s.origins[s.src.FeedOrigin]
	if o == nil || !o.registry.matches(u) {
		return nil, errors.New("feed_origin_blocked")
	}
	resp, e := o.get(ctx, u, etag, modified)
	s.record(kindFeed, u, resp, e)
	return resp, e
}

func (s strictFetcher) mediaAllowed(u *url.URL) bool {
	return pickOrigin(u, s.src.MediaOrigins, s.origins) != nil
}

func (s strictFetcher) getMedia(ctx context.Context, u *url.URL) (*http.Response, error) {
	o := pickOrigin(u, s.src.MediaOrigins, s.origins)
	if o == nil {
		return nil, errors.New("origin_path_blocked")
	}
	resp, e := o.get(ctx, u, "", "")
	s.record(kindMedia, u, resp, e)
	return resp, e
}

func (strictFetcher) artworkEnabled() bool { return false }
func (strictFetcher) getArtwork(context.Context, *url.URL) (*http.Response, error) {
	return nil, errors.New("artwork_not_supported")
}

// fetchRecord is one HTTP request (one redirect hop) in the private run report.
// It holds host names but never full URLs, queries or bodies.
type fetchRecord struct {
	Source     string `json:"source"`
	Kind       string `json:"kind"`
	Host       string `json:"host,omitempty"`
	Hop        int    `json:"hop,omitempty"`
	Status     int    `json:"status,omitempty"`
	TLSVersion string `json:"tls_version,omitempty"`
	Group      string `json:"tls_group,omitempty"`
	Declared   int64  `json:"declared_bytes,omitempty"`
	Error      string `json:"error,omitempty"`
	Started    int64  `json:"started,omitempty"`
}

type runReport struct {
	mu       sync.Mutex
	Version  int           `json:"version"`
	Started  int64         `json:"started"`
	Finished int64         `json:"finished"`
	Dropped  int           `json:"dropped,omitempty"`
	Fetches  []fetchRecord `json:"fetches"`
}

const maxReportRecords = 4096

func (r *runReport) add(x fetchRecord) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.Fetches) >= maxReportRecords {
		r.Dropped++
		return
	}
	r.Fetches = append(r.Fetches, x)
}

func (r *runReport) snapshot() []fetchRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]fetchRecord(nil), r.Fetches...)
}

// runReportName starts with a dot, which a source ID cannot, so it never
// collides with a checkpoint file in the private state directory.
const runReportName = ".run-report.json"

// nonHTTPPorts are well-known service ports a public source may never list
// in allow_ports, so a feed or redirect cannot aim the collector at mail,
// DNS, database, cache or container-API listeners. Ports below 1024 other
// than 443 are refused separately.
var nonHTTPPorts = map[int]bool{
	1080: true, 2375: true, 2376: true, 2379: true, 2380: true, 3306: true, 3389: true, 5432: true, 5984: true,
	6379: true, 6443: true, 9042: true, 9092: true, 9200: true, 9300: true, 10250: true, 11211: true, 27017: true,
}

func validateSource(src Source, origins map[string]*endpoint) error {
	switch src.mode() {
	case ModeStrict:
		u, _ := url.Parse(src.Feed)
		if len(src.AllowPorts) != 0 || origins[src.FeedOrigin] == nil || !origins[src.FeedOrigin].registry.matches(u) || len(src.MediaOrigins) > 32 {
			return errors.New("invalid_feed_registration")
		}
		for _, o := range src.MediaOrigins {
			if origins[o] == nil {
				return errors.New("unknown_media_origin")
			}
		}
	case ModePublic:
		if src.FeedOrigin != "" || len(src.MediaOrigins) != 0 || len(src.AllowPorts) > 8 {
			return errors.New("invalid_public_source")
		}
		seen := map[int]bool{}
		for _, p := range src.AllowPorts {
			if p < 1024 || p > 65535 || nonHTTPPorts[p] || seen[p] {
				return errors.New("invalid_public_port")
			}
			seen[p] = true
		}
		u, e := url.Parse(src.Feed)
		if e != nil {
			return errors.New("invalid_feed_url")
		}
		if _, e = publicURL(u, src.AllowPorts); e != nil {
			return e
		}
		if u.Fragment != "" || u.RawFragment != "" {
			return errors.New("public_url_invalid")
		}
	case ModeBundle:
		if src.Feed != "" || src.FeedOrigin != "" || len(src.MediaOrigins) != 0 || len(src.AllowPorts) != 0 {
			return errors.New("invalid_bundle_source")
		}
	default:
		return errors.New("unknown_source_mode")
	}
	return nil
}
