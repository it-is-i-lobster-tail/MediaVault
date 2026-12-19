package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbacktest"
)

// fakeScans records scans without running them, and the options of each
// start so handler tests can see what reached the scanner.
type fakeScans struct {
	store *library.Store
	mu    sync.Mutex
	opts  []scan.StartOptions
}

func (f *fakeScans) StartWith(ctx context.Context, libraryID string, opts scan.StartOptions) (scan.Scan, error) {
	sc, err := f.store.CreateScan(ctx, libraryID)
	if err == nil {
		f.mu.Lock()
		f.opts = append(f.opts, opts)
		f.mu.Unlock()
	}
	return sc, err
}

// started returns the options of every successful start so far.
func (f *fakeScans) started() []scan.StartOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]scan.StartOptions(nil), f.opts...)
}

func (f *fakeScans) Cancel(ctx context.Context, scanID string) error {
	return f.store.MarkScanFinished(ctx, scanID, scan.Cancelled, scan.Counters{}, "")
}

type fakeWorker struct{ err error }

func (f fakeWorker) Health(context.Context) (*worker.HealthInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &worker.HealthInfo{FFmpegVersion: "7.1", Roots: []string{"films"}}, nil
}

// env is a running API over the librarytest fixture with a fake issuer.
type env struct {
	t       *testing.T
	f       *librarytest.Fixture
	is      *oidctest.Issuer
	auth    *auth.Service
	srv     *api.Server
	edges   *edgecore.Service
	ts      *httptest.Server
	dataDir string
	media   string
	scans   *fakeScans
	// films is the "films" media root's directory.
	films string
	pb    *playback.Service
	pw    *playbacktest.FakeWorker
	hub   *events.Hub
	// The API and playback share one revision cache.
	acc *access.Service
	// prepareWait is envOpts.prepareWait.
	prepareWait time.Duration
	// mail records the sign-in codes the server would send.
	mail *recMailer
	// noDownloads and maxDownloads are envOpts'.
	noDownloads  bool
	maxDownloads int
	// downloadHold is envOpts.downloadHold.
	downloadHold api.DownloadHoldOptions
}

// testSigningKey signs the test servers' media URLs.
var testSigningKey = urlSigningKey(vault.GenerateKeyFile())

// urlSigningKey is the URL-signing key of a key file, as the server
// derives it.
func urlSigningKey(file []byte) vault.Key {
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		panic(err)
	}
	k, err := kr.URLSigningKey()
	if err != nil {
		panic(err)
	}
	return k
}

// playbackDeps builds the playback service (over an in-process fake media
// worker) and event hub of a test server.
func (e *env) playbackDeps(roots []config.Root) {
	e.t.Helper()
	signer, err := playback.NewSigner(testSigningKey)
	if err != nil {
		e.t.Fatal(err)
	}
	rm := map[string]string{}
	for _, r := range roots {
		rm[r.Name] = r.Path
		if r.Name == "films" {
			e.films = r.Path
		}
	}
	e.pw = playbacktest.New()
	e.pb, err = playback.New(playback.Deps{
		DB: e.f.DB, Access: e.acc, Library: e.f.Store, Worker: e.pw, Signer: signer, Roots: rm, DataDir: e.dataDir, PrepareWait: e.prepareWait,
		Downloads: playback.DownloadSettings{Enabled: !e.noDownloads, Levels: playback.DownloadLevels, LossyHDR: true, MaxPerDevice: e.maxDownloads},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	// Background work (subtitle conversions, job deletions) ends before the
	// data directory is removed.
	e.t.Cleanup(func() { _ = e.pb.Close(context.Background()) })
	e.hub = events.New(events.Options{})
	e.t.Cleanup(e.hub.Shutdown)
}

type envOpts struct {
	limits     *api.Limits
	directPlay api.DirectPlayOptions
	// prepareWait shortens playback's wait for background preparation.
	prepareWait time.Duration
	// keyframesGate, when set, holds the fake worker's keyframe calls.
	keyframesGate chan struct{}
	// noEmail and noPasskeys turn those sign-in methods off.
	noEmail, noPasskeys bool
	// appleAppIDs are served at /.well-known/apple-app-site-association.
	appleAppIDs []string
	// authMut adjusts the auth configuration.
	authMut func(*auth.Config)
	// noDownloads turns downloads off; maxDownloads bounds a device's
	// grants (0: the default).
	noDownloads  bool
	maxDownloads int
	// downloadHold tunes the download route's holds.
	downloadHold api.DownloadHoldOptions
}

func noLimits() *api.Limits { return &api.Limits{} }

// videoOnly is what the video server alone serves.
var videoOnly = []coregen.ServiceName{coregen.ServiceNameVideo}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	f := librarytest.Seed(t)
	is := oidctest.New()
	t.Cleanup(is.Close)
	e := &env{t: t, f: f, is: is, dataDir: t.TempDir(), media: t.TempDir(), scans: &fakeScans{store: f.Store}}
	var h http.Handler = http.NotFoundHandler()
	e.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	e.ts.Config.ConnContext = api.ConnContext // as core/cmd/mediavault wires it
	e.ts.Start()
	t.Cleanup(e.ts.Close)

	cfg := auth.DefaultConfig()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = is.URL, is.ClientID, is.ClientSecret
	cfg.CallbackURL = e.ts.URL + "/core/v1/auth/oidc/callback"
	cfg.Redirects = []string{config.DefaultRedirect}
	cfg.HTTPClient = is.Client()
	signInMethods(t, e, &cfg)
	if o.noEmail {
		cfg.Mailer = nil
	}
	if o.noPasskeys {
		cfg.Passkeys = nil
	}
	if o.authMut != nil {
		o.authMut(&cfg)
	}
	var err error
	if e.auth, err = auth.New(f.DB, cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.media, "Movies", "Alien (1979)"), 0o755); err != nil {
		t.Fatal(err)
	}
	roots := []config.Root{{Name: "films", Path: t.TempDir()}, {Name: "more", Path: e.media}}
	e.prepareWait = o.prepareWait
	e.noDownloads, e.maxDownloads, e.downloadHold = o.noDownloads, o.maxDownloads, o.downloadHold
	e.acc = access.New(f.DB, testKeys{}, nil)
	e.playbackDeps(roots)
	e.pw.KeyframesGate = o.keyframesGate
	// The edge link rides on the same host, so the access matrix walks
	// its routes too.
	edges, err := edgecore.New(edgecore.Deps{DB: f.DB, Keys: testTicketKeys{}, Access: e.acc})
	if err != nil {
		t.Fatal(err)
	}
	e.srv, err = api.New(api.Deps{
		Edges: edges, Auth: e.auth, Access: e.acc, Library: f.Store, Scans: e.scans, Worker: fakeWorker{}, Playback: e.pb, Events: e.hub,
		Roots: roots, DataDir: e.dataDir,
		Version: "test", Services: videoOnly, OIDCEnabled: true, SchemaVersion: 1, Limits: o.limits, DirectPlay: o.directPlay,
		AppleAppIDs: o.appleAppIDs, DownloadHold: o.downloadHold,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.edges = edges
	// As both servers wire it: the edge gate in front of everything. The
	// test client is a trusted proxy to it, so a request marked
	// X-MediaVault-Via: edge reads as one that came through the edge.
	h = edgecore.Enforce(edges, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, nil, e.srv.Handler())
	return e
}

// testTicketKeys gives every edge one fixed ticket key, and the core
// two others.
type testTicketKeys struct{}

func (testTicketKeys) EdgeTicketKey(string) (vault.Key, error) {
	return vault.KeyFromBytes(bytes.Repeat([]byte{0x42}, 32))
}

func (testTicketKeys) CoreTicketKey() (vault.Key, error) {
	return vault.KeyFromBytes(bytes.Repeat([]byte{0x43}, 32))
}

func (testTicketKeys) CoreAudienceTicketKey() (vault.Key, error) {
	return vault.KeyFromBytes(bytes.Repeat([]byte{0x44}, 32))
}

// tokens is a signed-in session.
type tokens struct {
	coregen.TokenSet
}

const clientRedirect = "http://127.0.0.1:53111/callback"

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// signIn runs the whole broker flow through the HTTP handlers.
func (e *env) signIn(subject, name, deviceID string) tokens {
	e.t.Helper()
	verifier, challenge := oidctest.PKCE()
	body := map[string]any{
		"redirect_uri": clientRedirect, "state": "client-state", "code_challenge": challenge,
		"device_name": "test device", "device_platform": "cli",
	}
	if deviceID != "" {
		body["device_id"] = deviceID
	}
	var start coregen.OIDCStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/oidc/start", "", body), 200, &start)
	e.is.SetIdentity(map[string]any{"sub": subject, "name": name})
	cb, err := e.is.Authorize(start.AuthorizationURL)
	if err != nil {
		e.t.Fatal(err)
	}
	if !strings.HasPrefix(cb.String(), e.ts.URL+"/core/v1/auth/oidc/callback") {
		e.t.Fatalf("issuer redirected to %s", cb)
	}
	resp, err := noRedirect.Get(cb.String())
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		e.t.Fatalf("callback: %s", resp.Status)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), clientRedirect+"?") {
		e.t.Fatalf("callback redirected to %q", resp.Header.Get("Location"))
	}
	if loc.Query().Get("state") != "client-state" || loc.Query().Get("code") == "" {
		e.t.Fatalf("callback redirect %q lacks code or state", loc)
	}
	var ts coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": loc.Query().Get("code"), "code_verifier": verifier}), 200, &ts)
	return tokens{ts}
}

// personas signs in the access-matrix callers: bob (no library access),
// alice (Films and TV), and an admin without any library access.
func (e *env) personas() (bob, alice, admin tokens) {
	e.t.Helper()
	ctx := context.Background()
	bob = e.signIn("sub-bob", "Bob", "")
	alice = e.signIn("sub-alice", "Alice", "")
	if err := e.setLibraries(ctx, alice.User.ID, false, []string{e.f.Films.ID, e.f.TV.ID}); err != nil {
		e.t.Fatal(err)
	}
	admin = e.signIn("sub-admin", "Admin", "")
	yes := true
	if _, err := e.auth.UpdateUser(ctx, admin.User.ID, auth.UserPatch{IsAdmin: &yes}); err != nil {
		e.t.Fatal(err)
	}
	return bob, alice, admin
}

type result struct {
	status int
	header http.Header
	body   []byte
}

func (e *env) do(method, path, token string, body any) result {
	e.t.Helper()
	return e.doHeaders(method, path, token, body, nil)
}

func (e *env) doHeaders(method, path, token string, body any, hdr map[string]string) result {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		j, err := json.Marshal(b)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		e.t.Fatal(err)
	}
	return result{resp.StatusCode, resp.Header, b}
}

func (e *env) mustJSON(r result, want int, dst any) {
	e.t.Helper()
	if r.status != want {
		e.t.Fatalf("status %d, want %d: %s", r.status, want, r.body)
	}
	if dst != nil {
		if err := json.Unmarshal(r.body, dst); err != nil {
			e.t.Fatalf("decode %s: %v", r.body, err)
		}
	}
}

// problem decodes and checks a problem response.
func (e *env) problem(r result, status int, code string) apigen.Problem {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("status %d, want %d (%s): %s", r.status, status, code, r.body)
	}
	if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
		e.t.Fatalf("Content-Type %q, want application/problem+json", ct)
	}
	var p apigen.Problem
	if err := json.Unmarshal(r.body, &p); err != nil {
		e.t.Fatalf("decode problem %s: %v", r.body, err)
	}
	if p.Code != code || int(p.Status) != status || p.Title == "" || p.Type == "" {
		e.t.Fatalf("problem %+v, want status %d code %q", p, status, code)
	}
	if p.RequestID == nil || *p.RequestID != r.header.Get("X-Request-Id") || *p.RequestID == "" {
		e.t.Fatalf("problem request_id %v does not match X-Request-Id %q", p.RequestID, r.header.Get("X-Request-Id"))
	}
	return p
}

func (e *env) setLibraries(ctx context.Context, user string, all bool, ids []string) error {
	owner := access.Actor{UserID: e.f.AdminID}
	old, err := e.acc.ListShares(ctx, owner, access.ShareFilter{GranteeID: user})
	if err != nil {
		return err
	}
	for _, sh := range old {
		if err := e.acc.Revoke(ctx, owner, sh.ID); err != nil {
			return err
		}
	}
	if all {
		ids = []string{e.f.Films.ID, e.f.TV.ID, e.f.Tube.ID}
	}
	for _, id := range ids {
		if _, err := e.acc.Share(ctx, owner, access.ShareInput{Kind: access.KindLibrary, ResourceID: id, GranteeID: user, Action: access.Download}); err != nil {
			return err
		}
	}
	return nil
}
