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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	audiocore "github.com/it-is-i-lobster-tail/mediavault/audio/core"
	audio "github.com/it-is-i-lobster-tail/mediavault/audio/server"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
)

func main() {
	if err := run(os.Args[1:], os.Getenv, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "mediavault:", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) > 0 && args[0] != "serve" || len(args) > 1 {
		return errors.New("usage: mediavault [serve]")
	}
	video.RestrictUmask()
	vcfg, err := video.LoadConfig(getenv)
	if err != nil {
		return err
	}
	// The audio side still reads its JSON configuration file; without one
	// music, audiobooks and podcasts are off.
	var acfg *audio.Config
	if path := getenv("NEPTONE_CONFIG"); path != "" {
		c, err := audio.LoadConfig(path)
		if err != nil {
			return fmt.Errorf("NEPTONE_CONFIG: %w", err)
		}
		acfg = &c
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ln, err := net.Listen("tcp", vcfg.Listen)
	if err != nil {
		return fmt.Errorf("CUEMARKD_LISTEN: %w", err)
	}
	return serve(ctx, ln, vcfg, acfg, log)
}

// serve runs everything on ln until ctx ends or a part fails.
func serve(ctx context.Context, ln net.Listener, vcfg video.Config, acfg *audio.Config, log *slog.Logger) error {
	defer ln.Close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	vs, err := video.Start(ctx, vcfg, version(), log)
	if err != nil {
		return err
	}
	// audioDone stays nil, never ready, without an audio side.
	var audioDone chan error
	var listener atomic.Pointer[http.Handler]
	if acfg != nil {
		audioDone = make(chan error, 1)
		check := tokenCheck(vs.Auth())
		go func() {
			err := audio.Serve(ctx, *acfg, audio.ServeOptions{Ready: func(a *audio.App) {
				h := a.TokenHandler(check)
				listener.Store(&h)
			}})
			listener.Store(nil)
			audioDone <- err
		}()
	} else {
		log.Info("NEPTONE_CONFIG is not set: music, audiobooks and podcasts are off")
	}

	hs := &http.Server{
		Handler:           routes(vs.Handler(), &listener, vcfg.TrustedProxies),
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
	case err := <-audioDone:
		// The audio side stopped on its own (its database was fenced,
		// or a listener failed): the process stops with it, so an
		// orchestrator restarts the whole server.
		result = errors.New("audio: stopped")
		if err != nil {
			result = fmt.Errorf("audio: %w", err)
		}
		audioDone = nil
	}
	log.Info("mediavault shutting down")
	listener.Store(nil)
	stop()
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vs.EndStreams()
	if err := hs.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("http shutdown", "err", err)
	}
	vs.Close(shutCtx)
	if audioDone != nil {
		if err := <-audioDone; err != nil && result == nil {
			result = fmt.Errorf("audio: %w", err)
		}
	}
	return result
}

// routes sends /v1/ to the audio API and everything else to the HTTP host
// that serves the core and video APIs (core/httpapi). The
// audio API is told the client's address as the video API works it out:
// X-Forwarded-For only from CUEMARKD_TRUSTED_PROXIES.
func routes(videoH http.Handler, listener *atomic.Pointer[http.Handler], trusted []netip.Prefix) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			videoH.ServeHTTP(w, r)
			return
		}
		h := listener.Load()
		if h == nil {
			// Not configured, still opening (a standby waiting for the
			// database), or shutting down.
			w.Header().Set("Retry-After", "5")
			audiocore.WriteError(w, audiocore.Problem{Status: http.StatusServiceUnavailable, Code: "service_unavailable"})
			return
		}
		r2 := r.Clone(r.Context())
		if a := auth.ClientIP(r, trusted); a.IsValid() {
			r2.RemoteAddr = netip.AddrPortFrom(a, 0).String()
		}
		r2.Header.Del("X-Forwarded-For")
		(*h).ServeHTTP(w, r2)
	})
}

// version is the module version the binary was built from.
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "devel"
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
		return audiocore.TokenOwner{UserID: p.UserID, DeviceID: p.DeviceID}, nil
	}
}
