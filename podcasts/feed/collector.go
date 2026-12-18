package podfeed

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/podcasts/collectortls"
)

var uriInMetadata = regexp.MustCompile(`(?i)https?://[^\s<>]+`)

func redactURLs(s string) string {
	return strings.TrimSpace(uriInMetadata.ReplaceAllString(s, "[link omitted]"))
}

var hostname = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

type Origin struct {
	ID           string   `json:"id"`
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	IPs          []string `json:"ips"`
	Prefixes     []string `json:"prefixes"`
	Cert         string   `json:"cert"`
	Key          string   `json:"key"`
	OwnCA        string   `json:"own_ca"`
	PeerCA       string   `json:"peer_ca"`
	QualifiedAt  string   `json:"qualified_at"`
	AllowPrivate bool     `json:"allow_private,omitempty"`
}
type Source struct {
	ID string `json:"id"`
	// Mode is "strict" (default when omitted), "public" or "bundle".
	Mode         string   `json:"mode,omitempty"`
	Feed         string   `json:"feed,omitempty"`
	FeedOrigin   string   `json:"feed_origin,omitempty"`
	MediaOrigins []string `json:"media_origins,omitempty"`
	// AllowPorts lists non-443 HTTPS ports a public source may use.
	AllowPorts []int `json:"allow_ports,omitempty"`
}
type Registry struct {
	Version int      `json:"version"`
	Origins []Origin `json:"origins"`
	Sources []Source `json:"sources"`
}
type endpoint struct {
	registry Origin
	client   *http.Client
}
type Ledger struct {
	Episode  Episode `json:"episode"`
	URL      string  `json:"url,omitempty"`
	Needed   bool    `json:"needed,omitempty"`
	Acquired bool    `json:"acquired,omitempty"`
	Failed   int     `json:"failed,omitempty"`
	Next     int64   `json:"next,omitempty"`
	// Image is the item's declared image URL; ImageURL/ImageDigest the one
	// last staged; ImageFailed/ImageNext back off failed image fetches.
	Image       string `json:"image,omitempty"`
	ImageURL    string `json:"image_url,omitempty"`
	ImageDigest string `json:"image_digest,omitempty"`
	ImageFailed int    `json:"image_failed,omitempty"`
	ImageNext   int64  `json:"image_next,omitempty"`
}
type checkpoint struct {
	Resource        string            `json:"resource"`
	ETag            string            `json:"etag,omitempty"`
	Modified        string            `json:"last_modified,omitempty"`
	Title           string            `json:"title,omitempty"`
	Publisher       string            `json:"publisher,omitempty"`
	Ledger          map[string]Ledger `json:"ledger"`
	Generation      int64             `json:"generation"`
	Next            int64             `json:"next"`
	Failures        int               `json:"failures,omitempty"`
	Paused          bool              `json:"paused,omitempty"`
	LastReservation string            `json:"last_reservation,omitempty"`
	TTLMinutes      int64             `json:"ttl_minutes,omitempty"`
	LastSuccess     int64             `json:"last_success,omitempty"`
	LastBatch       string            `json:"last_batch,omitempty"`
	ArtworkURL      string            `json:"artwork_url,omitempty"`
	ArtworkDigest   string            `json:"artwork_digest,omitempty"`
}
type journal struct {
	Batch string     `json:"batch"`
	Value checkpoint `json:"value"`
}
type fetchError struct {
	code   string
	retry  time.Time
	paused bool
}

func (e fetchError) Error() string { return e.code }

var errFetchUnavailable = errors.New("source_unavailable")

func validAddress(a netip.Addr, private bool) bool {
	if !a.IsValid() || a.Is4In6() || !a.IsGlobalUnicast() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.Zone() != "" {
		return false
	}
	// Known shared-carrier and platform metadata infrastructure is never an origin.
	if netip.MustParsePrefix("100.64.0.0/10").Contains(a) || netip.MustParsePrefix("192.0.0.0/24").Contains(a) || netip.MustParseAddr("168.63.129.16") == a || netip.MustParseAddr("fd00:ec2::254") == a {
		return false
	}
	return private || !a.IsPrivate()
}
func validateOrigin(o Origin) error {
	if !SafeID(o.ID) || !hostname.MatchString(o.Host) || strings.Contains(o.Host, "..") || !strings.Contains(o.Host, ".") || net.ParseIP(o.Host) != nil || o.Port < 1 || o.Port > 65535 || len(o.IPs) == 0 || len(o.IPs) > 16 || len(o.Prefixes) == 0 || len(o.Prefixes) > 16 {
		return errors.New("invalid_origin")
	}
	if t, e := time.Parse(time.RFC3339, o.QualifiedAt); e != nil || t.After(time.Now()) {
		return errors.New("origin_not_qualified")
	}
	for _, p := range []string{o.Cert, o.Key, o.OwnCA, o.PeerCA} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return errors.New("invalid_credential_path")
		}
	}
	for _, p := range o.Prefixes {
		if p == "/" || !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") || path.Clean(p)+"/" != p || strings.ContainsAny(p, "%?#\\\r\n") {
			return errors.New("invalid_origin_prefix")
		}
	}
	seen := map[netip.Addr]bool{}
	for _, s := range o.IPs {
		a, e := netip.ParseAddr(s)
		if e != nil || !validAddress(a, o.AllowPrivate) || seen[a] {
			return errors.New("invalid_origin_ip")
		}
		seen[a] = true
	}
	return nil
}
func (o Origin) matches(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.ForceQuery || !strings.EqualFold(u.Hostname(), o.Host) || u.RawPath != "" || len(u.String()) > 4096 {
		return false
	}
	x := "443"
	if u.Port() != "" {
		x = u.Port()
	}
	if x != strconv.Itoa(o.Port) || (!strings.EqualFold(u.Host, o.Host) && !strings.EqualFold(u.Host, net.JoinHostPort(o.Host, x))) || path.Clean(u.Path) != u.Path || strings.ContainsAny(u.Path, "\\%\x00\r\n") {
		return false
	}
	for _, p := range o.Prefixes {
		if strings.HasPrefix(u.Path, p) {
			return true
		}
	}
	return false
}
func dialPublisher(ctx context.Context, raw net.Conn, cfg *tls.Config) (net.Conn, error) {
	cfg = cfg.Clone()
	if len(cfg.Certificates) != 1 {
		raw.Close()
		return nil, errors.New("collector_identity_missing")
	}
	cert := cfg.Certificates[0]
	requested := false
	cfg.Certificates = nil
	cfg.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		// Check supported signature and intended trust request before returning the identity.
		if e := info.SupportsCertificate(&cert); e != nil {
			return nil, errors.New("collector_identity_not_acceptable")
		}
		requested = true
		return &cert, nil
	}
	conn := tls.Client(raw, cfg)
	if e := conn.HandshakeContext(ctx); e != nil {
		raw.Close()
		return nil, e
	}
	if !requested {
		raw.Close()
		return nil, errors.New("publisher_did_not_request_collector_identity")
	}
	return conn, nil
}

type readIdle struct{ net.Conn }

func (c readIdle) Read(p []byte) (int, error) {
	if e := c.SetReadDeadline(time.Now().Add(30 * time.Second)); e != nil {
		return 0, e
	}
	return c.Conn.Read(p)
}
func makeEndpoint(o Origin) (*endpoint, error) {
	if e := validateOrigin(o); e != nil {
		return nil, e
	}
	cfg, e := collectortls.LoadCollector(o.Cert, o.Key, o.OwnCA, o.PeerCA, o.Host)
	if e != nil {
		return nil, errors.New("collector_credentials_invalid")
	}
	tr := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 32768, MaxConnsPerHost: 1, ResponseHeaderTimeout: 20 * time.Second,
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("plaintext_dial_forbidden")
		},
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || !strings.EqualFold(addr, net.JoinHostPort(o.Host, strconv.Itoa(o.Port))) {
				return nil, errors.New("unexpected_dial_target")
			}
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			dialer := net.Dialer{Timeout: 3 * time.Second}
			for _, ip := range o.IPs {
				raw, e := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(o.Port)))
				if e == nil {
					return dialPublisher(ctx, readIdle{raw}, cfg)
				}
			}
			return nil, errFetchUnavailable
		},
	}
	return &endpoint{o, &http.Client{Transport: tr, Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func retryAfter(h string) time.Time {
	now := time.Now()
	max := now.Add(7 * 24 * time.Hour)
	if s, e := strconv.ParseInt(strings.TrimSpace(h), 10, 64); e == nil && s > 0 {
		if s > 7*86400 {
			return max
		}
		return now.Add(time.Duration(s) * time.Second)
	}
	if t, e := http.ParseTime(h); e == nil && t.After(now) {
		if t.After(max) {
			return max
		}
		return t
	}
	return time.Time{}
}
func (ep *endpoint) get(ctx context.Context, u *url.URL, etag, modified string) (*http.Response, error) {
	if !ep.registry.matches(u) {
		return nil, errors.New("origin_path_blocked")
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return nil, errors.New("origin_path_blocked")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "MediaVault-Podcasts-Collector/1")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if modified != "" {
		req.Header.Set("If-Modified-Since", modified)
	}
	resp, e := ep.client.Do(req)
	if e != nil {
		return nil, errFetchUnavailable
	}
	switch resp.StatusCode {
	case 200, 304:
		if ce := resp.Header.Get("Content-Encoding"); ce != "" && ce != "identity" {
			resp.Body.Close()
			return nil, errors.New("content_encoding_unsupported")
		}
		return resp, nil
	default:
		resp.Body.Close()
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
			return nil, fetchError{code: "redirect_needs_review", paused: true}
		case 410:
			return nil, fetchError{code: "source_removed", paused: true}
		case 429, 503:
			return nil, fetchError{code: "source_backoff", retry: retryAfter(resp.Header.Get("Retry-After"))}
		default:
			return nil, fetchError{code: "unexpected_source_status"}
		}
	}
}
func stageAudio(ctx context.Context, f sourceFetcher, u *url.URL, dir string, name string, max int64) (string, int64, error) {
	if max > MaxAudio {
		max = MaxAudio
	}
	if max < 1 {
		return "", 0, errors.New("audio_capacity_unavailable")
	}
	resp, e := f.getMedia(ctx, u)
	if e != nil {
		return "", 0, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > max {
		return "", 0, errors.New("audio_size_limit")
	}
	return stageBody(resp, dir, name, max)
}

// stageBody writes at most max bytes of resp to dir/name and returns the
// SHA-256 digest; a short or oversize body leaves nothing behind.
func stageBody(resp *http.Response, dir string, name string, max int64) (string, int64, error) {
	f, e := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0640)
	if e != nil {
		return "", 0, errors.New("audio_staging_failed")
	}
	defer f.Close()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(f.Name())
		}
	}()
	hash := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, hash), io.LimitReader(resp.Body, max+1))
	if e != nil || n < 1 || n > max || resp.ContentLength >= 0 && resp.ContentLength != n {
		return "", 0, errors.New("audio_incomplete")
	}
	if e = f.Sync(); e != nil {
		return "", 0, errors.New("audio_staging_failed")
	}
	if e = f.Close(); e != nil {
		return "", 0, errors.New("audio_staging_failed")
	}
	ok = true
	return hex.EncodeToString(hash.Sum(nil)), n, nil
}
func readFile(root *os.Root, name string, max int64, out any) error {
	f, e := OpenRegular(root, name)
	if e != nil {
		return e
	}
	defer f.Close()
	return strictJSON(f, max, out)
}
func readConfig(name string, out any) error {
	f, e := os.Open(name)
	if e != nil {
		return e
	}
	defer f.Close()
	return strictJSON(f, MaxFeed, out)
}
func hashText(x string) string { d := sha256.Sum256([]byte(x)); return hex.EncodeToString(d[:]) }
func shortID(src string, g int64) string {
	return "online-" + hashText(src)[:24] + "-" + strconv.FormatInt(g, 10)
}
func rootWithDirectory(name string) (*os.Root, error) {
	if !filepath.IsAbs(name) || filepath.Clean(name) != name {
		return nil, errors.New("invalid_worker_root")
	}
	return os.OpenRoot(name)
}
func latest(keys []string, m map[string]Ledger) {
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := m[keys[i]].Episode.Published, m[keys[j]].Episode.Published
		if a == b {
			return keys[i] < keys[j]
		}
		return a > b
	})
}
func acquire(ctx context.Context, src Source, origins map[string]*endpoint, st checkpoint, stage, state string, requests *os.Root) (checkpoint, error) {
	return acquireWith(ctx, src, strictFetcher{src: src, origins: origins}, st, stage, state, requests)
}

func acquireWith(ctx context.Context, src Source, fetch sourceFetcher, st checkpoint, stage, state string, requests *os.Root) (checkpoint, error) {
	now := time.Now()
	ru, e := url.Parse(src.Feed)
	if e != nil {
		return st, errors.New("invalid_feed_url")
	}
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	resp, e := fetch.getFeed(rctx, ru, st.ETag, st.Modified)
	if e != nil {
		return st, e
	}
	var f Feed
	fresh := resp.StatusCode == 200
	if fresh {
		f, e = Parse(resp.Body)
	}
	resp.Body.Close()
	if e != nil {
		return st, e
	}
	if !fresh && st.Title == "" {
		return st, errors.New("unexpected_not_modified")
	}
	var r Reservation
	reserved := readFile(requests, src.ID+".json", 64<<10, &r) == nil && r.Source == src.ID && SafeID(r.ID) && r.Bytes > 0 && r.Bytes <= 2*MaxAudio && r.Expires > now.Unix() && r.Expires <= now.Add(24*time.Hour).Unix() && r.ID != st.LastReservation && len(r.EpisodeKeys) <= 100
	// Build the snapshot without mutating the last committed checkpoint.
	ledger := make(map[string]Ledger, len(st.Ledger))
	for k, v := range st.Ledger {
		if fresh {
			v.Episode.InFeed = false
		}
		ledger[k] = v
	}
	s := st
	s.Ledger = ledger
	changed := fresh
	if fresh {
		s.Title, s.Publisher = compact(redactURLs(f.Title), 512), compact(redactURLs(f.Publisher), 512)
		var initial []string
		current := map[string]bool{}
		s.TTLMinutes = int64(f.TTL / time.Minute)
		for _, row := range f.Items {
			x := row.Episode
			x.Title, x.Notes = compact(redactURLs(x.Title), 512), compact(redactURLs(x.Notes), 2048)
			current[x.Key] = true
			if p, ok := ledger[x.Key]; ok {
				if p.Episode.Title != x.Title && p.Episode.Published != "" && x.Published != "" && p.Episode.Published != x.Published {
					return st, errors.New("episode_identity_conflict")
				}
				if p.URL != row.Enclosure {
					p.Needed = p.Needed || p.Acquired
					p.Next, p.Failed = 0, 0
				}
				if p.Image != row.Image {
					p.ImageFailed, p.ImageNext = 0, 0
				}
				p.Episode, p.URL, p.Image = x, row.Enclosure, row.Image
				ledger[x.Key] = p
			} else {
				ledger[x.Key] = Ledger{Episode: x, URL: row.Enclosure, Needed: st.Title != "" && x.Status == "pending", Image: row.Image}
				if x.Status == "pending" {
					initial = append(initial, x.Key)
				}
			}
		}
		if st.Title == "" {
			latest(initial, ledger)
			if len(initial) > 3 {
				initial = initial[:3]
			}
			for _, k := range initial {
				v := ledger[k]
				v.Needed = true
				ledger[k] = v
			}
		}
		if len(ledger) > MaxEntries {
			// Previous metadata/audio remains in SQLite. Free collector slots
			// only for records absent from the live feed with no queued retry.
			var discard []string
			for k, v := range ledger {
				if !current[k] && !v.Needed {
					discard = append(discard, k)
				}
			}
			latest(discard, ledger)
			for len(discard) > 0 && len(ledger) > MaxEntries {
				k := discard[len(discard)-1]
				discard = discard[:len(discard)-1]
				delete(ledger, k)
			}
			if len(ledger) > MaxEntries {
				return st, errors.New("durable_ledger_full")
			}
		}
		s.ETag, s.Modified = resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")
		if len(s.ETag) > 512 {
			s.ETag = ""
		}
		if _, e := http.ParseTime(s.Modified); e != nil {
			s.Modified = ""
		}
	}
	if reserved {
		for _, k := range r.EpisodeKeys {
			if v, ok := ledger[k]; ok && v.Episode.InFeed && v.URL != "" {
				v.Needed = true
				ledger[k] = v
			}
		}
	}
	// Always report a newly blocked media origin without dialing it.
	for k, v := range ledger {
		if v.URL != "" {
			u, _ := url.Parse(v.URL)
			if !fetch.mediaAllowed(u) && v.Episode.Status != "blocked" {
				v.Episode.Status = "blocked"
				ledger[k] = v
				changed = true
			}
		}
	}
	gen := st.Generation + 1
	id := shortID(src.ID, gen)
	b := Batch{Version: 1, Source: src.ID, Generation: gen, ID: id, Title: s.Title, Publisher: s.Publisher}
	// An online metadata batch uses no audio reservation. Failed/expired transfers do not publish audio.
	temp, e := os.MkdirTemp(stage, ".collect-")
	if e != nil {
		return st, errors.New("staging_unavailable")
	}
	defer os.RemoveAll(temp)
	if e = os.Chmod(temp, 0750); e != nil {
		return st, errors.New("staging_unavailable")
	}
	all := make([]string, 0, len(ledger))
	for k := range ledger {
		all = append(all, k)
	}
	latest(all, ledger)
	remaining := r.Bytes
	tried := 0
	downloaded := false

	index := map[string]int{}
	for _, k := range all {
		v := ledger[k]
		x := v.Episode
		x.Artwork = nil
		index[k] = len(b.Episodes)
		if reserved && tried < 2 && remaining > 0 && v.Needed && now.Unix() >= v.Next && x.Status == "pending" && v.URL != "" && time.Now().Unix() < r.Expires {
			u, _ := url.Parse(v.URL)
			if fetch.mediaAllowed(u) {
				tried++
				name := hashText(k) + ".audio"
				audioCtx, stop := context.WithDeadline(ctx, time.Unix(r.Expires, 0))
				d, n, e := stageAudio(audioCtx, fetch, u, temp, name, remaining)
				stop()
				if e == nil && time.Now().Unix() < r.Expires {
					changed = true
					downloaded = true
					remaining -= n
					x.File, x.Digest, x.Bytes, x.Status = id+"/"+name, d, n, "available"
					v.Needed, v.Acquired, v.Next, v.Failed = false, true, 0, 0
					ledger[k] = v
				} else if e == nil {
					_ = os.Remove(filepath.Join(temp, name))
				} else {
					v.Failed = min(v.Failed+1, 8)
					v.Next = now.Add(time.Duration(1<<v.Failed) * time.Minute).Unix()
					var fe fetchError
					if errors.As(e, &fe) {
						if fe.retry.Unix() > v.Next {
							v.Next = fe.retry.Unix()
						}
						if fe.paused {
							x.Status = "blocked"
							v.Episode.Status = "blocked"
							ledger[k] = v
							changed = true
						}
					}
					ledger[k] = v
				}
			}
		}
		b.Episodes = append(b.Episodes, x)
	}
	if downloaded {
		b.Reservation, b.ReservationExpires = r.ID, r.Expires
	}
	// Public sources stage the show cover when the feed names a new one. A
	// failed artwork fetch never fails the batch; it is retried on the next
	// changed feed.
	if fresh && fetch.artworkEnabled() && f.Artwork != "" && f.Artwork != st.ArtworkURL {
		if au, e := url.Parse(f.Artwork); e == nil {
			actx, stop := context.WithTimeout(ctx, 3*time.Minute)
			if resp, e := fetch.getArtwork(actx, au); e == nil {
				d, n, e := stageBody(resp, temp, "artwork", MaxArtwork)
				resp.Body.Close()
				if e == nil {
					// getArtwork already required the sniffed type to match the
					// (normalised) declared one; record the sniffed spelling.
					typ := sniffFile(filepath.Join(temp, "artwork"))
					b.Artwork = &Artwork{File: id + "/artwork", Digest: d, Bytes: n, Type: typ}
					s.ArtworkURL, s.ArtworkDigest = f.Artwork, d
					changed = true
				}
			}
			stop()
		}
	}
	if fresh && fetch.artworkEnabled() {
		stageEpisodeArtwork(ctx, fetch, temp, id, all, ledger, s.ArtworkURL, f.Artwork, b.Episodes, index, now)
	}
	if tried > 0 {
		s.LastReservation = r.ID
	}
	// Do not let stable jitter turn an hourly scheduler into a two-hour
	// scheduler for feeds whose publisher TTL is at most one hour.
	d := sha256.Sum256([]byte(src.ID))
	ttl := max(time.Hour-time.Duration(d[0])*time.Second, time.Duration(s.TTLMinutes)*time.Minute)
	s.Next = now.Add(ttl).Unix()

	s.Failures, s.Paused, s.LastSuccess = 0, false, now.Unix()
	if !changed {
		return s, nil
	}
	if b.validate(true) != nil {
		return st, errors.New("staging_manifest_invalid")
	}
	if e = atomicJSON(temp, "batch.json", b); e != nil {
		return st, errors.New("staging_write_failed")
	}
	s.Generation, s.LastBatch = gen, id
	// A private write-ahead record commits validators and retry ledger only when
	// the corresponding immutable staged directory has been durably published.
	if e = atomicJSON(state, src.ID+".pending", journal{id, s}); e != nil {
		return st, errors.New("checkpoint_write_failed")
	}
	if e = os.Rename(temp, filepath.Join(stage, id)); e != nil {
		return st, errors.New("batch_rename_failed")
	}
	if e = syncDir(stage); e != nil {
		return st, errors.New("staging_sync_failed")
	}
	return s, nil
}
func pickOrigin(u *url.URL, ids []string, origins map[string]*endpoint) *endpoint {
	for _, id := range ids {
		if e := origins[id]; e != nil && e.registry.matches(u) {
			return e
		}
	}
	return nil
}
func recoverCheckpoint(stateRoot, stageRoot *os.Root, stage, state string, src Source) (checkpoint, error) {
	item := checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}
	if e := readFile(stateRoot, src.ID+".json", 24<<20, &item); e != nil && !errors.Is(e, os.ErrNotExist) {
		return item, errors.New("checkpoint_invalid")
	}
	if item.Ledger == nil || len(item.Ledger) > MaxEntries {
		return item, errors.New("checkpoint_invalid")
	}
	var j journal
	if e := readFile(stateRoot, src.ID+".pending", 24<<20, &j); e == nil {
		if !SafeID(j.Batch) || j.Value.LastBatch != j.Batch || j.Value.Generation < item.Generation || len(j.Value.Ledger) > MaxEntries {
			return item, errors.New("invalid_pending_checkpoint")
		}
		f, e := OpenRegular(stageRoot, j.Batch+"/batch.json")
		if e == nil {
			b, e := readBatch(f, true)
			f.Close()
			if e != nil || b.Source != src.ID || b.ID != j.Batch || b.Generation != j.Value.Generation {
				return item, errors.New("pending_checkpoint_mismatch")
			}
			if e = atomicJSON(state, src.ID+".json", j.Value); e != nil {
				return item, errors.New("checkpoint_recovery_failed")
			}
			item = j.Value
		} else if !errors.Is(e, os.ErrNotExist) {
			return item, errors.New("staging_recovery_failed")
		}
		if e = os.Remove(filepath.Join(state, src.ID+".pending")); e != nil {
			return item, e
		}
		if e = syncDir(state); e != nil {
			return item, e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return item, errors.New("checkpoint_recovery_failed")
	}
	if item.Resource != src.Feed {
		item.Resource = src.Feed
		item.ETag = ""
		item.Modified = ""
		item.Next = 0
		item.Failures = 0
		item.Paused = false
	}
	return item, nil
}
func cleanup(stageRoot, reqRoot *os.Root, stage string, src Source, st checkpoint) error {
	entries, e := boundedDir(stage, 4096)
	if e != nil || len(entries) > 4096 {
		return errors.New("staging_directory_limit")
	}
	for _, en := range entries {
		n := en.Name()
		if !en.IsDir() || !SafeID(n) || !strings.HasPrefix(n, "online-"+hashText(src.ID)[:24]+"-") {
			continue
		}
		var ack Ack
		if readFile(reqRoot, "acks/"+n+".json", 4096, &ack) != nil || ack.ID != n || ack.Source != src.ID {
			continue
		}
		file, e := OpenRegular(stageRoot, n+"/batch.json")
		if e != nil {
			continue
		}
		b, e := readBatch(file, true)
		file.Close()
		if e != nil || b.ID != n || b.Source != src.ID || b.Generation > st.Generation {
			continue
		}
		if e = os.RemoveAll(filepath.Join(stage, n)); e != nil {
			return errors.New("staging_cleanup_failed")
		}
	}
	return nil
}
func Collect(ctx context.Context, registry, stage, state, requests string) error {
	return collect(ctx, registry, stage, state, requests, defaultPublicOptions())
}

func collect(ctx context.Context, registry, stage, state, requests string, opts publicOptions) (err error) {
	if !filepath.IsAbs(registry) || stage == state || stage == requests || state == requests {
		return errors.New("distinct_worker_paths_required")
	}
	private, e := rootWithDirectory(state)
	if e != nil {
		return errors.New("collector_state_unavailable")
	}
	defer private.Close()
	public, e := rootWithDirectory(stage)
	if e != nil {
		return errors.New("staging_unavailable")
	}
	defer public.Close()
	req, e := rootWithDirectory(requests)
	if e != nil {
		return errors.New("requests_unavailable")
	}
	defer req.Close()
	var cfg Registry
	if e = readConfig(registry, &cfg); e != nil || cfg.Version != 1 || len(cfg.Origins) > 64 || len(cfg.Sources) == 0 || len(cfg.Sources) > 128 {
		return errors.New("invalid_collector_registry")
	}
	strictSources := 0
	for _, src := range cfg.Sources {
		if src.mode() == ModeStrict {
			strictSources++
		}
	}
	if strictSources > 0 && len(cfg.Origins) == 0 {
		return errors.New("invalid_collector_registry")
	}
	origins := map[string]*endpoint{}
	hostPorts := map[string]bool{}
	for _, o := range cfg.Origins {
		if !SafeID(o.ID) {
			return errors.New("invalid_origin_id")
		}
		addr := net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
		if origins[o.ID] != nil || hostPorts[addr] {
			return errors.New("duplicate_origin")
		}
		ep, e := makeEndpoint(o)
		if e != nil {
			return fmt.Errorf("%s: %w", o.ID, e)
		}
		origins[o.ID] = ep
		hostPorts[addr] = true
	}
	// Only the single collector uses this reserved temp prefix. Invalid or
	// terminated runs cannot consume staging capacity indefinitely.
	entries, e := boundedDir(stage, 4096)
	if e != nil || len(entries) > 4096 {
		return errors.New("staging_directory_limit")
	}
	for _, en := range entries {
		if en.IsDir() && strings.HasPrefix(en.Name(), ".collect-") {
			if e = os.RemoveAll(filepath.Join(stage, en.Name())); e != nil {
				return errors.New("temp_cleanup_failed")
			}
		}
	}
	seen := map[string]bool{}
	for _, src := range cfg.Sources {
		if !SafeID(src.ID) || seen[src.ID] {
			return errors.New("invalid_feed_registration")
		}
		seen[src.ID] = true
		if e := validateSource(src, origins); e != nil {
			return fmt.Errorf("%s: %w", src.ID, e)
		}
	}
	report := &runReport{Version: 1, Started: time.Now().Unix()}
	defer func() {
		report.Finished = time.Now().Unix()
		report.Fetches = report.snapshot()
		if e := atomicJSON(state, runReportName, report); e != nil && err == nil {
			err = errors.New("run_report_write_failed")
		}
	}()
	limiter := newHostLimiter(opts.minInterval)
	var result error
	for _, src := range cfg.Sources {
		if src.mode() == ModeBundle {
			// Offline bundles arrive through the staging directory from the
			// operator; the collector has nothing to fetch for them.
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		st, e := recoverCheckpoint(private, public, stage, state, src)
		if e != nil {
			return fmt.Errorf("%s: %w", src.ID, e)
		}
		if e = cleanup(public, req, stage, src, st); e != nil {
			return e
		}
		if st.Paused || time.Now().Unix() < st.Next {
			continue
		}
		var fetch sourceFetcher = strictFetcher{src: src, origins: origins, report: report}
		if src.mode() == ModePublic {
			fetch = newPublicFetcher(src, opts, limiter, report)
		}
		next, e := acquireWith(ctx, src, fetch, st, stage, state, req)
		if e != nil {
			// A pending publish must be recovered before any subsequent state update.
			if _, se := private.Lstat(src.ID + ".pending"); se == nil {
				return fmt.Errorf("%s: %w", src.ID, e)
			}
			next = st
			next.Failures++
			if next.Failures > 8 {
				next.Failures = 8
			}
			pause := time.Now().Add(time.Duration(1<<next.Failures) * time.Minute)
			var fe fetchError
			if errors.As(e, &fe) {
				next.Paused = fe.paused
				if fe.retry.After(pause) {
					pause = fe.retry
				}
			}
			next.Next = pause.Unix()
			result = errors.Join(result, fmt.Errorf("%s: %w", src.ID, e))
		}
		if e = atomicJSON(state, src.ID+".json", next); e != nil {
			return errors.New("checkpoint_write_failed")
		}
		if e = os.Remove(filepath.Join(state, src.ID+".pending")); e != nil && !errors.Is(e, os.ErrNotExist) {
			return errors.New("checkpoint_unlink_failed")
		}
		if e = syncDir(state); e != nil {
			return errors.New("checkpoint_sync_failed")
		}
	}
	return result
}

// stageEpisodeArtwork stages, newest episodes first, up to MaxEpisodeArtwork
// episode images the feed names that differ from the show cover and from the
// image last staged for the episode. Like the show cover, a failure never
// fails the batch: the episode keeps its previous image (or the show's) and
// the fetch is retried, with backoff, on a later changed feed. One URL shared
// by several episodes is fetched once.
func stageEpisodeArtwork(ctx context.Context, fetch sourceFetcher, temp, batch string, order []string, ledger map[string]Ledger, showURL, feedShowURL string, eps []Episode, index map[string]int, now time.Time) {
	staged := map[string]*Artwork{}
	failed := map[string]bool{}
	fetched := 0
	for _, k := range order {
		v := ledger[k]
		want := v.Image
		if want == "" || want == v.ImageURL || want == showURL || want == feedShowURL || !v.Episode.InFeed || now.Unix() < v.ImageNext || failed[want] {
			continue
		}
		a := staged[want]
		if a == nil {
			if fetched >= MaxEpisodeArtwork {
				continue
			}
			fetched++
			a = fetchEpisodeArtwork(ctx, fetch, temp, batch, want)
			if a == nil {
				failed[want] = true
				v.ImageFailed = min(v.ImageFailed+1, 8)
				v.ImageNext = now.Add(time.Duration(1<<v.ImageFailed) * time.Hour).Unix()
				ledger[k] = v
				continue
			}
			staged[want] = a
		}
		art := *a
		eps[index[k]].Artwork = &art
		v.ImageURL, v.ImageDigest, v.ImageFailed, v.ImageNext = want, a.Digest, 0, 0
		ledger[k] = v
	}
}

func fetchEpisodeArtwork(ctx context.Context, fetch sourceFetcher, temp, batch, raw string) *Artwork {
	u, e := url.Parse(raw)
	if e != nil {
		return nil
	}
	actx, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	resp, e := fetch.getArtwork(actx, u)
	if e != nil {
		return nil
	}
	defer resp.Body.Close()
	name := "image-" + hashText(raw)[:32]
	d, n, e := stageBody(resp, temp, name, MaxArtwork)
	if e != nil {
		_ = os.Remove(filepath.Join(temp, name))
		return nil
	}
	typ := sniffFile(filepath.Join(temp, name))
	if typ != "image/jpeg" && typ != "image/png" {
		_ = os.Remove(filepath.Join(temp, name))
		return nil
	}
	return &Artwork{File: batch + "/" + name, Digest: d, Bytes: n, Type: typ}
}
