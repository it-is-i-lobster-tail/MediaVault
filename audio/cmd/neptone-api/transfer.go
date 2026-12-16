package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
)

func transfer(c server.Config, args []string) error {
	fs := flag.NewFlagSet("transfer", flag.ContinueOnError)
	source := fs.String("sqlite-state", "", "absolute path to a stopped SQLite installation's state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *source == "" || fs.NArg() != 0 {
		return errors.New("expected transfer -sqlite-state /path/to/stopped/state")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := core.TransferSQLite(ctx, c, *source, server.Modules()...); err != nil {
		return err
	}
	slog.Info("postgresql_transfer_completed", "database", c.Storage.Database)
	return nil
}
