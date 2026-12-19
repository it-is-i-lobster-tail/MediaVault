// Command mediavault-media is the media worker: the only MediaVault process that
// opens media files with ffprobe and ffmpeg. It serves the worker protocol
// (see media/worker) to MediaVault on the cluster-internal network and holds
// no database, no secrets and no state.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

const prog = "mediavault-media"

func main() {
	os.Exit(run(os.LookupEnv, os.Stderr))
}

// startupError is a problem with the configuration or the environment it
// names (roots, ffmpeg, ffprobe): printed one line per problem, exit 2.
type startupError struct{ err error }

func (e startupError) Error() string { return e.err.Error() }

// run is the worker's life: its exit code.
func run(lookup func(string) (string, bool), stderr io.Writer) int {
	cfg, err := config.LoadWorker(lookup)
	if rerr := config.CheckRoots("MEDIAVAULT_MEDIA_ROOTS", cfg.Roots); rerr != nil {
		err = errors.Join(err, rerr)
	}
	if err != nil {
		return logging.Report(stderr, prog, err)
	}
	log := logging.New(stderr, cfg.LogLevel, cfg.LogFormat, prog)
	slog.SetDefault(log)
	return exitCode(serve(cfg, log), stderr, log)
}

// exitCode reports how serve ended: a startupError as one line per
// problem (exit 2), anything else as one log line (exit 1).
func exitCode(err error, stderr io.Writer, log *slog.Logger) int {
	var se startupError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &se):
		return logging.Report(stderr, prog, se.err)
	}
	log.Error("mediavault-media stopped", "error", err)
	return 1
}

func serve(cfg config.Worker, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	srv, err := mediaworker.New(ctx, mediaworker.Config{
		Roots:                 cfg.RootMap(),
		ScratchDir:            cfg.ScratchDir,
		ScratchOnDisk:         cfg.ScratchOnDisk,
		FFmpegPath:            cfg.FFmpeg,
		FFprobePath:           cfg.FFprobe,
		MaxConcurrent:         cfg.MaxConcurrent,
		MaxInteractive:        cfg.MaxInteractive,
		MaxHLSJobs:            cfg.MaxHLSJobs,
		MaxDownloadJobs:       cfg.MaxDownloadJobs,
		HLSScratchBytes:       cfg.HLSScratchBytes,
		HLSTotalScratchBytes:  cfg.HLSTotalScratchBytes,
		MaxTranscodes:         cfg.MaxTranscodes,
		X264Preset:            cfg.X264Preset,
		HWAccel:               cfg.HWAccel,
		VAAPIDevice:           cfg.VAAPIDevice,
		MaxGPUTranscodes:      cfg.MaxGPUTranscodes,
		NVENCPreset:           cfg.NVENCPreset,
		GPUEnv:                cfg.GPUEnv,
		MaxDownloadEncodes:    cfg.MaxDownloadEncodes,
		DownloadX265Preset:    cfg.DownloadX265Preset,
		DownloadCRFHigh:       cfg.DownloadCRFHigh,
		DownloadCRFMedium:     cfg.DownloadCRFMedium,
		DownloadCRFLow:        cfg.DownloadCRFLow,
		DownloadMaxRateHigh:   cfg.DownloadMaxRateHigh,
		DownloadMaxRateMedium: cfg.DownloadMaxRateMedium,
		DownloadMaxRateLow:    cfg.DownloadMaxRateLow,
		DownloadCacheBytes:    cfg.DownloadCacheBytes,
		Logger:                log,
	})
	if err != nil {
		return startupErr(err)
	}
	defer srv.Close()
	if !srv.ScratchTmpfs() {
		log.Warn("mediavault-media scratch is not a tmpfs: segments and encodes may reach a disk; MEDIAVAULT_MEDIA_SCRATCH_ON_DISK is for tests and development only")
	}

	roots := make([]string, 0, len(cfg.Roots))
	for _, r := range cfg.Roots {
		roots = append(roots, r.Name)
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		var oe *net.OpError
		if errors.As(err, &oe) && oe.Err != nil {
			err = oe.Err
		}
		return fmt.Errorf("MEDIAVAULT_MEDIA_LISTEN: cannot listen on %s: %w", cfg.Listen, err)
	}
	log.Info("mediavault-media starting",
		"listen", ln.Addr().String(),
		"roots", roots,
		"ffmpeg_version", srv.FFmpegVersion(),
		"ffprobe_version", srv.FFprobeVersion(),
		"hwaccel", cfg.HWAccel,
		"gpu_encoder", srv.HWEncoder(),
	)
	// The scratch directory is a tmpfs (checked by New), logged as fast
	// so that only an override's disk scratch sharing a device with the
	// media is warned about.
	layout := []storagelayout.Dir{{Setting: "MEDIAVAULT_MEDIA_SCRATCH", Path: cfg.ScratchDir, Tier: storagelayout.Fast}}
	for _, r := range cfg.Roots {
		layout = append(layout, storagelayout.Dir{Setting: "MEDIAVAULT_MEDIA_ROOTS " + r.Name, Path: r.Path, Tier: storagelayout.Cold, Media: true})
	}
	storagelayout.Log(log, layout)

	hs := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// Jobs may queue (QueueWait) and run (30s) before writing a
		// multi-megabyte image response. Keyframe, subtitle and HLS
		// segment handlers extend their own deadline.
		WriteTimeout:   2 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("mediavault-media shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := hs.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// startupErr turns a mediaworker.New error into one line per problem that
// names the variable to fix. ffmpeg and ffprobe problems come typed; the
// remaining start-up checks are told apart by their message.
func startupErr(err error) error {
	var lines []error
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	for _, e := range errs {
		var te *mediaworker.ToolError
		var ge *mediaworker.GPUError
		msg := e.Error()
		switch {
		case errors.Is(e, mediaworker.ErrScratchNotTmpfs):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_SCRATCH", Msg: "not a tmpfs; the worker keeps plaintext media only in memory: mount a tmpfs there, or set MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow for tests and development only"})
		case errors.Is(e, mediaworker.ErrScratchTooSmall):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_SCRATCH", Msg: "too small for MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES plus MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES plus 512 MiB for segments being written: grow the tmpfs (Compose: MEDIAVAULT_MEDIA_SCRATCH_SIZE) or lower the caps (" + e.Error() + ")"})
		case errors.Is(e, mediaworker.ErrCacheOverScratch):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", Msg: "at most MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES; the cache is held beside that total, so the scratch tmpfs needs room for both (" + e.Error() + ")"})
		case errors.As(e, &ge):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_HWACCEL", Msg: "nvidia: " + ge.Err.Error()})
		case errors.As(e, &te):
			v := "MEDIAVAULT_MEDIA_FFPROBE"
			if te.Tool == "ffmpeg" {
				v = "MEDIAVAULT_MEDIA_FFMPEG"
			}
			lines = append(lines, &config.Error{Var: v, Msg: fmt.Sprintf("%s %q: %v", te.Tool, te.Path, te.Err)})
		case strings.Contains(msg, "scratch dir"):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_SCRATCH", Msg: msg})
		case strings.Contains(msg, "root"):
			lines = append(lines, &config.Error{Var: "MEDIAVAULT_MEDIA_ROOTS", Msg: msg})
		default:
			return err
		}
	}
	return startupError{errors.Join(lines...)}
}
