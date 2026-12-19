// Command mediavault is the MediaVault server: one process holding the
// account directory and every product. Sign-in and the account answer
// under /core/v1 (and /.well-known/apple-app-site-association), video
// under /api/v1, music, audiobooks and podcasts under /v1, all on one
// listener behind the front door (core/frontdoor). Access tokens from the
// core API are accepted by every product, checked in-process.
//
// It is the composition root, so unlike the rest of core it imports the
// products.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgenode"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/websession"
	podcast "github.com/it-is-i-lobster-tail/mediavault/podcasts"
	audiocore "github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
	webhost "github.com/it-is-i-lobster-tail/mediavault/webApp/host"
)

// The command line is video/servercmd's: `mediavault user`, `keys` and
// `healthcheck` work without a running server; serve is run. `mediavault
// edge` is the edge node: the same binary in its own mode, reading only its
// own settings (core/edgenode).
func main() {
	if len(os.Args) > 1 && os.Args[1] == "edge" {
		os.Exit(runEdge(os.Args[2:], os.Environ(), os.Stderr))
	}
	os.Exit(servercmd.Main(run, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func runEdge(args, environ []string, stderr io.Writer) int {
	return edgenode.Main(args, environ, logging.BuildVersion(), stderr)
}

func run(getenv func(string) string, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return runUntil(ctx, getenv, stderr)
}

// runUntil is run but for the signals, so that a test can end it.
func runUntil(ctx context.Context, getenv func(string) string, stderr io.Writer) error {
	video.RestrictUmask()
	vcfg, err := video.LoadConfig(getenv)
	if err != nil {
		return servercmd.ConfigError(err)
	}
	// The audio side still reads its JSON configuration file; without one
	// music, audiobooks and podcasts are off.
	var acfg *audioserver.Config
	if path := getenv("MEDIAVAULT_AUDIO_CONFIG"); path != "" {
		c, err := audioserver.LoadConfig(path)
		if err != nil {
			return servercmd.ConfigError(fmt.Errorf("MEDIAVAULT_AUDIO_CONFIG: %w", err))
		}
		acfg = &c
	}
	// The web app is optional too: without its build directory the server
	// is the APIs alone. web stays a nil interface then, not a nil
	// *webhost.Handler, which routes would take for a web app.
	var web http.Handler
	if dir := getenv("MEDIAVAULT_WEB_DIR"); dir != "" {
		h, err := webhost.Open(dir)
		if err != nil {
			return servercmd.ConfigError(fmt.Errorf("MEDIAVAULT_WEB_DIR: %w", err))
		}
		defer h.Close()
		web = h
	}
	// The origin store: unset, there is none and the edge link serves
	// no object.
	store, err := objectstore.LoadSettings(getenv, "")
	if err != nil {
		return servercmd.ConfigError(err)
	}
	var origin objectstore.Store
	if store.Configured() {
		if origin, err = store.Open(); err != nil {
			return servercmd.ConfigError(err)
		}
		if c, ok := origin.(io.Closer); ok {
			defer c.Close()
		}
	}
	log := logging.New(stderr, vcfg.LogLevel, vcfg.LogFormat, "mediavault")
	slog.SetDefault(log)
	log.Info("mediavault starting", "config", vcfg, "audio", acfg != nil, "web", web != nil)
	storagelayout.Log(log, layoutDirs(vcfg, acfg))

	ln, err := net.Listen("tcp", vcfg.Listen)
	if err != nil {
		return fmt.Errorf("MEDIAVAULT_LISTEN: %w", err)
	}
	return serve(ctx, ln, vcfg, acfg, web, origin, log)
}

// serve runs everything on ln until ctx ends or a part fails.
func serve(ctx context.Context, ln net.Listener, vcfg video.Config, acfg *audioserver.Config, web http.Handler, origin objectstore.Store, log *slog.Logger) error {
	defer ln.Close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	vs, err := video.Start(ctx, vcfg, logging.BuildVersion(), log, edges(vcfg, origin, log), services(acfg, web != nil))
	if err != nil {
		return err
	}
	// Music, audiobooks and podcasts use the same database and the same
	// accounts; without their configuration file they are off.
	var as *audioserver.App
	var audioH http.Handler
	audioBg := make(chan struct{})
	if acfg != nil {
		c := *acfg
		if c.SyncCursorKey, err = vcfg.Keyring.SyncCursorKey(); err == nil {
			as, err = audioserver.Open(c, vs.DB(), vs.Access(), log)
		}
		if err != nil {
			stop()
			vs.Close(context.Background())
			return fmt.Errorf("MEDIAVAULT_AUDIO_CONFIG: %w", err)
		}
		vs.Auth().BeforeSessionsEnd(as.SessionsEnding)
		audioH = as.Handler(tokenCheck(vs.Auth()))
		go func() { defer close(audioBg); as.Run(ctx) }()
	} else {
		close(audioBg)
		log.Info("MEDIAVAULT_AUDIO_CONFIG is not set: music, audiobooks and podcasts are off")
	}

	if es := vs.Edges(); es != nil {
		es.SetSearchIndex(edge.Video, feederIndex{vs.SearchFeeder()})
		if as != nil {
			for _, sv := range []edge.Service{edge.Music, edge.Audiobooks, edge.Podcasts} {
				if f := as.SearchFeeder(string(sv)); f != nil {
					es.SetSearchIndex(sv, feederIndex{f})
				}
			}
		}
	}

	hs := &http.Server{
		Handler:           vs.EdgeGate(routes(vs.Handler(), audioH, web, vcfg.TrustedProxies)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// No WriteTimeout: direct play, HLS and audio streams run for
		// hours. The video API sets per-request deadlines itself.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:    func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		ConnContext:    video.ConnContext,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("mediavault listening", "addr", ln.Addr().String(), "audio", acfg != nil)

	var result error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		result = fmt.Errorf("serve: %w", err)
	}
	log.Info("mediavault shutting down")
	stop()
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vs.EndStreams()
	if err := hs.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("http shutdown", "error", err)
	}
	// The audio side goes first: it uses the database the video server
	// closes.
	<-audioBg
	if as != nil {
		as.Close()
	}
	vs.Close(shutCtx)
	return result
}

// services are what serve mounts: video always, music and audiobooks
// with the audio configuration, podcasts only with its podcasts section,
// the web app with its build directory.
func services(audio *audioserver.Config, web bool) []coregen.ServiceName {
	out := []coregen.ServiceName{coregen.ServiceNameVideo}
	if audio != nil {
		out = append(out, coregen.ServiceNameMusic, coregen.ServiceNameAudiobooks)
		if podcast.Configured(*audio) {
			out = append(out, coregen.ServiceNamePodcasts)
		}
	}
	if web {
		out = append(out, coregen.ServiceNameWeb)
	}
	return out
}

// edges builds the core's half of the edge link. Ticket keys come from
// the key file, so without one there is no link.
func edges(vcfg video.Config, origin objectstore.Store, log *slog.Logger) video.Edges {
	if vcfg.Keyring == nil {
		log.Info("MEDIAVAULT_KEY_FILE is not set: the edge link is off")
		return nil
	}
	return func(d *sql.DB, sessions edgecore.Sessions, a *access.Service) (*edgecore.Service, error) {
		// No audit log yet: the core's (MV-221) becomes Audit here.
		// The catalog gets no library keys and no store, so nothing on
		// the link can publish or decrypt; the link reads the origin's
		// ciphertext as stored.
		catalog := blobs.New(d, nil, nil, log)
		svc, err := edgecore.New(edgecore.Deps{DB: d, Keys: vcfg.Keyring, Access: a, Rights: a, Sessions: sessions, Placements: libraryPlacements{a}, Catalog: catalog, Objects: origin, PublicURL: vcfg.PublicURL, Logger: log})
		if err != nil {
			return nil, err
		}
		// The server's one access service: a change made anywhere in the
		// process wakes the waiting policy polls at once.
		a.OnChange(func(context.Context, access.Change) { svc.AccessChanged() })
		return svc, nil
	}
}

// feederIndex is a product's search index as the edge link reads it.
type feederIndex struct{ f *feed.Feeder }

func (x feederIndex) Name() string { return x.f.Status().Index }

func (x feederIndex) Applied() (int64, bool) {
	st := x.f.Status()
	return st.AppliedSeq, st.Ready
}

func (x feederIndex) Keys(after edgecore.SearchKey, limit int, keep func(string) bool) []edgecore.SearchKey {
	keys := x.f.Keys(feed.Key{Kind: after.Kind, ID: after.ID}, limit, keep)
	out := make([]edgecore.SearchKey, len(keys))
	for i, k := range keys {
		out[i] = edgecore.SearchKey{Kind: k.Kind, ID: k.ID}
	}
	return out
}

// Load hands the link each document whole (linkDoc), from one Feeder.Load,
// so a page is one state of the database.
func (x feederIndex) Load(ctx context.Context, keys []edgecore.SearchKey) ([]edgecore.SearchDoc, error) {
	in := make([]feed.Key, len(keys))
	for i, k := range keys {
		in[i] = feed.Key{Kind: k.Kind, ID: k.ID}
	}
	docs, err := x.f.Load(ctx, in)
	if err != nil {
		return nil, err
	}
	out := make([]edgecore.SearchDoc, len(docs))
	for i, d := range docs {
		if out[i], err = linkDoc(d); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// linkDoc is d as the edge link carries it: the whole document in its own
// JSON, so whatever shared/search.Document holds reaches the edge, and its
// key and scope beside it for the link to page and filter on.
func linkDoc(d search.Document) (edgecore.SearchDoc, error) {
	if d.Fields == nil {
		d.Fields = []string{} // the wire's fields are a list, never null
	}
	b, err := json.Marshal(d)
	if err != nil {
		return edgecore.SearchDoc{}, fmt.Errorf("search document for the edge: %w", err)
	}
	return edgecore.SearchDoc{Kind: d.Kind, ID: d.ID, Library: d.Scope, JSON: b}, nil
}

// libraryPlacements checks edge placements against the libraries table.
// Only whole libraries reach it: edgecore refuses collections and items
// until the products can check that one exists.
type libraryPlacements struct{ a *access.Service }

func (l libraryPlacements) CheckPlacement(ctx context.Context, p edge.Placement) (string, error) {
	if p.Scope != edge.ScopeLibrary {
		return "only whole libraries can be placed", nil
	}
	kind, err := l.a.LibraryKind(ctx, p.RefID)
	if errors.Is(err, access.ErrNotFound) {
		return "no such library", nil
	}
	if err != nil {
		return "", err
	}
	if edge.ServiceOfLibraryKind(kind) != p.Service {
		return "the library is not one of this service's", nil
	}
	return "", nil
}

// routes sends /v1/ to the audio API, the rest of the API paths to the
// HTTP host that serves the core and video APIs (core/httpapi), and, when
// the web app is on, every other path to its pages, by edge.HandlerOf:
// the edge gate classifies with the same function. Browser sessions
// (core/websession) apply to all three APIs alike. The audio API is told
// the client's address as the video API works it out: X-Forwarded-For
// only from MEDIAVAULT_TRUSTED_PROXIES.
func routes(videoH, audioH, web http.Handler, trusted []netip.Prefix) http.Handler {
	apis := websession.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if edge.HandlerOf(r.URL.Path) != edge.HandlerAudio {
			videoH.ServeHTTP(w, r)
			return
		}
		if audioH == nil {
			audiocore.WriteError(w, audiocore.ErrNotFound)
			return
		}
		r2 := r.Clone(r.Context())
		if a := auth.ClientIP(r, trusted); a.IsValid() {
			r2.RemoteAddr = netip.AddrPortFrom(a, 0).String()
		}
		r2.Header.Del("X-Forwarded-For")
		audioH.ServeHTTP(w, r2)
	}))
	if web == nil {
		return apis
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if edge.HandlerOf(r.URL.Path) != edge.HandlerWeb {
			apis.ServeHTTP(w, r)
			return
		}
		web.ServeHTTP(w, r)
	})
}

// layoutDirs are every directory the server is configured with, video's
// and audio's together, so that a fast directory of either product on the
// device of either product's media is warned about.
func layoutDirs(vcfg video.Config, acfg *audioserver.Config) []storagelayout.Dir {
	dirs := video.LayoutDirs(vcfg)
	if acfg != nil {
		dirs = append(dirs, acfg.LayoutDirs()...)
	}
	return dirs
}

// tokenCheck is the audio API's view of the account directory.
func tokenCheck(dir *auth.Service) audiocore.TokenCheck {
	return func(ctx context.Context, token string) (audiocore.TokenOwner, error) {
		check := dir.Authenticate
		if audiocore.ReadOnlyAuth(ctx) {
			check = dir.AuthenticateReadOnly
		}
		p, err := check(ctx, token)
		switch {
		case errors.Is(err, auth.ErrTokenExpired):
			return audiocore.TokenOwner{}, audiocore.ErrTokenExpired
		case errors.Is(err, auth.ErrUnauthenticated):
			return audiocore.TokenOwner{}, audiocore.ErrTokenInvalid
		case err != nil:
			return audiocore.TokenOwner{}, err
		}
		return audiocore.TokenOwner{UserID: p.UserID, DeviceID: p.DeviceID, Admin: p.IsAdmin, Revision: p.AccessRevision}, nil
	}
}
