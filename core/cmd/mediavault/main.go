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
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgenode"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/websession"
	audiocore "github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
	webhost "github.com/it-is-i-lobster-tail/mediavault/webApp/host"
)

// The command line is the video server's (video/servercmd): the same
// database and settings, so `mediavault user` and `healthcheck` are its
// subcommands unchanged; only serve differs. `mediavault edge` is the edge node: the same binary in its own mode,
// reading only its own settings (core/edgenode).
func main() {
	if len(os.Args) > 1 && os.Args[1] == "edge" {
		os.Exit(runEdge(os.Args[2:], os.Environ(), os.Stderr))
	}
	os.Exit(servercmd.RunAs("mediavault", run, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func runEdge(args, environ []string, stderr io.Writer) int {
	return edgenode.Main(args, environ, servercmd.BuildVersion(), stderr)
}

func run(args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) > 0 {
		return errors.New("serve takes no arguments")
	}
	video.RestrictUmask()
	vcfg, err := video.LoadConfig(getenv)
	if err != nil {
		return err
	}
	// The audio side still reads its JSON configuration file; without one
	// music, audiobooks and podcasts are off.
	var acfg *audioserver.Config
	if path := getenv("MEDIAVAULT_AUDIO_CONFIG"); path != "" {
		c, err := audioserver.LoadConfig(path)
		if err != nil {
			return fmt.Errorf("MEDIAVAULT_AUDIO_CONFIG: %w", err)
		}
		acfg = &c
	}
	// The web app is optional too: without its build directory the server
	// is the APIs alone.
	web, closeWeb, err := openWeb(getenv("MEDIAVAULT_WEB_DIR"))
	if err != nil {
		return fmt.Errorf("MEDIAVAULT_WEB_DIR: %w", err)
	}
	defer closeWeb()
	// The origin store: unset, there is none and the edge link serves
	// no object.
	store, err := objectstore.LoadSettings(getenv, "")
	if err != nil {
		return err
	}
	var origin objectstore.Store
	if store.Configured() {
		if origin, err = store.Open(); err != nil {
			return err
		}
		if c, ok := origin.(io.Closer); ok {
			defer c.Close()
		}
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	slog.SetDefault(log)
	storagelayout.Log(log, layoutDirs(vcfg, acfg))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ln, err := net.Listen("tcp", vcfg.Listen)
	if err != nil {
		return fmt.Errorf("MEDIAVAULT_LISTEN: %w", err)
	}
	return serve(ctx, ln, vcfg, acfg, web, origin, log)
}

// openWeb opens the web app's build directory. With none it returns a nil
// interface: a nil *webhost.Handler inside an http.Handler would read as a
// web app, and every page path would panic instead of answering 404.
func openWeb(dir string) (http.Handler, func(), error) {
	if dir == "" {
		return nil, func() {}, nil
	}
	h, err := webhost.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	return h, func() { h.Close() }, nil
}

// serve runs everything on ln until ctx ends or a part fails.
func serve(ctx context.Context, ln net.Listener, vcfg video.Config, acfg *audioserver.Config, web http.Handler, origin objectstore.Store, log *slog.Logger) error {
	defer ln.Close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	vcfg.Services = services(acfg, web)
	vs, err := video.Start(ctx, vcfg, servercmd.BuildVersion(), log, edges(vcfg, origin, log))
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
			as, err = audioserver.Open(c, vs.DB())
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
		log.Warn("http shutdown", "err", err)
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
		catalog := blobs.New(d, nil, nil)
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
// HTTP host that serves the core and video APIs (core/httpapi), and every
// other path to the web app's pages (a 404 when it is off), by
// edge.HandlerOf: the edge gate classifies with the same function. Browser sessions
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
		// Pages are the web app's paths whether or not it is on, so without
		// it they are a plain 404, not the APIs' deny-by-default 401.
		web = http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if edge.HandlerOf(r.URL.Path) != edge.HandlerWeb {
			apis.ServeHTTP(w, r)
			return
		}
		web.ServeHTTP(w, r)
	})
}

// services are the services this server runs, as getServerInfo lists
// them directly and the edge policy filters them through the edge.
func services(acfg *audioserver.Config, web http.Handler) []string {
	out := []string{string(edge.Video)}
	if acfg != nil {
		out = append(out, string(edge.Music), string(edge.Audiobooks))
		if acfg.Podcasts != nil {
			out = append(out, string(edge.Podcasts))
		}
	}
	if web != nil {
		out = append(out, string(edge.Web))
	}
	return out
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
		p, err := dir.Authenticate(ctx, token)
		switch {
		case errors.Is(err, auth.ErrTokenExpired):
			return audiocore.TokenOwner{}, audiocore.ErrTokenExpired
		case errors.Is(err, auth.ErrUnauthenticated):
			return audiocore.TokenOwner{}, audiocore.ErrTokenInvalid
		case err != nil:
			return audiocore.TokenOwner{}, err
		}
		return audiocore.TokenOwner{UserID: p.UserID, DeviceID: p.DeviceID, Admin: p.IsAdmin}, nil
	}
}
