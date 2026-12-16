package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
)

func fail(e error) {
	if e != nil {
		slog.Error("command_failed", "reason", e)
		os.Exit(1)
	}
}
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	path := os.Getenv("NEPTONE_CONFIG")
	if path == "" {
		path = "/etc/neptone/config.json"
	}
	c, e := server.LoadConfig(path)
	if e != nil {
		fail(errors.New("could not load validated config"))
	}
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"serve"}
	}
	switch args[0] {
	case "init":
		if len(args) != 1 {
			fail(errors.New("unexpected init arguments"))
		}
		fail(server.Initialize(c))
	case "transfer":
		fail(transfer(c, args[1:]))
	case "probe":
		if len(args) != 2 {
			fail(errors.New("expected probe readiness|liveness"))
		}
		fail(probe(c, args[1]))
	case "approve-removal":
		fs := flag.NewFlagSet("approve-removal", flag.ExitOnError)
		lib := fs.String("library", "", "library ID")
		digest := fs.String("digest", "", "approved manifest SHA-256")
		_ = fs.Parse(args[1:])
		fail(server.ApproveRemoval(c, *lib, *digest))
	case "recover-operator":
		fs := flag.NewFlagSet("recover-operator", flag.ExitOnError)
		enrollment := fs.String("enrollment", "", "trusted local enrollment file for a new operator key")
		reset := fs.Bool("disable-existing", false, "disable every restored device and remove every restored library grant")
		_ = fs.Parse(args[1:])
		if !*reset || *enrollment == "" {
			fail(errors.New("explicit recovery enrollment and -disable-existing required"))
		}
		fail(server.RecoverOperator(c, *enrollment))
	case "serve", "serve-admin":
		if len(args) != 1 {
			fail(errors.New("unexpected serve arguments"))
		}
		// Use a distinct command so an older image cannot silently start
		// the shared listener when deployed with split administration.
		if args[0] == "serve-admin" {
			fail(configureAdminBind(&c))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		fail(server.Serve(ctx, c, server.ServeOptions{}))
	default:
		fail(errors.New("expected serve, serve-admin, init, transfer, probe, approve-removal or recover-operator"))
	}
}
func probe(c server.Config, name string) error {
	max := 11 * time.Second
	if name == "readiness" {
		max = 16 * time.Second
	} else if name != "liveness" {
		return errors.New("invalid probe name")
	}
	s, e := os.Stat(filepath.Join(c.ScratchDir, name))
	if e != nil || time.Since(s.ModTime()) > max || time.Since(s.ModTime()) < -time.Second {
		return errors.New("probe marker unavailable or stale")
	}
	return nil
}
