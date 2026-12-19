package servercmd

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys/librarykeysdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

const (
	keysInitLine   = "keys init --out PATH"
	keysRotateLine = "keys rotate-root [--batch N]"
)

// keysCmd is `keys init`, the only way a key file comes into being (serve
// never makes one, so a server pointed at a missing file stops instead of
// starting under keys nothing else holds), and `keys rotate-root`.
func keysCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "rotate-root" {
		return rotateRootCmd(args[1:], getenv, stdout, stderr)
	}
	if len(args) == 0 || args[0] != "init" {
		return usageError{msg: "keys: want init or rotate-root; usage: " + prog + " " + keysInitLine + " | " + keysRotateLine}
	}
	fs := flag.NewFlagSet("keys init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "path of the new key file (required)")
	if err := parseFlags(fs, args[1:], keysInitLine); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return usageError{msg: "keys init takes no arguments; usage: " + prog + " " + keysInitLine}
	case *out == "":
		return usageError{msg: "keys init: --out is required; usage: " + prog + " " + keysInitLine}
	}
	path, err := filepath.Abs(*out)
	if err != nil {
		return usageError{msg: fmt.Sprintf("keys init: --out %q: %v", *out, err)}
	}
	// The same places serve refuses, as far as they are configured here.
	dataDir := strings.TrimSpace(getenv("MEDIAVAULT_DATA_DIR"))
	var roots []config.Root
	if v := strings.TrimSpace(getenv("MEDIAVAULT_MEDIA_ROOTS")); v != "" {
		if roots, err = config.ParseRoots(v); err != nil {
			return configError{&config.Error{Var: "MEDIAVAULT_MEDIA_ROOTS", Msg: err.Error()}}
		}
	}
	if err := config.CheckKeyFilePlace(path, dataDir, roots); err != nil {
		return fmt.Errorf("keys init: %w", err)
	}
	if err := checkKeyDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("keys init: %w", err)
	}
	b := vault.GenerateKeyFile()
	defer clear(b)
	kr, err := vault.ParseKeyFile(b)
	if err != nil {
		return fmt.Errorf("keys init: %w", err)
	}
	if err := writeNewFile(path, b); err != nil {
		return fmt.Errorf("keys init: %w", err)
	}
	id := kr.RootKeyID()
	fmt.Fprintf(stdout, "key file: %s\nroot key id: %x\n", path, id)
	return nil
}

// rotateRootCmd rewraps every library key under the key file's first
// root line (librarykeys.RotateRoot) and prints counts only: a root key's
// id is derived from the key, so it is not printed.
func rotateRootCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("keys rotate-root", flag.ContinueOnError)
	fs.SetOutput(stderr)
	batch := fs.Int("batch", 100, "library keys rewrapped per transaction")
	if err := parseFlags(fs, args, keysRotateLine); err != nil {
		return err
	}
	if fs.NArg() > 0 || *batch < 1 {
		return usageError{msg: "usage: " + prog + " " + keysRotateLine + " (N at least 1)"}
	}
	server.RestrictUmask()
	cfg, err := config.LoadServer(getenv)
	if cfg.KeyFile == "" {
		err = errors.Join(err, &config.Error{Var: "MEDIAVAULT_KEY_FILE", Msg: "required: the key file whose first root line the keys move under"})
	}
	if cfg.Store.Kind == "" {
		err = errors.Join(err, &config.Error{Var: "MEDIAVAULT_STORE", Msg: "required: the library keys' objects are rewritten in the store"})
	}
	if err != nil {
		return configError{err}
	}
	ctx := context.Background()
	log := logging.New(stderr, max(cfg.LogLevel, slog.LevelWarn), cfg.LogFormat, prog)
	d, err := server.OpenDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer d.Close()
	st, err := server.OpenStore(cfg.Store)
	if err != nil {
		return err
	}
	if c, ok := st.(io.Closer); ok {
		defer c.Close()
	}
	if err := server.CheckStore(ctx, cfg.Store, st, log); err != nil {
		return err
	}
	root := cfg.Keyring.RootKeyID()
	before, err := librarykeysdb.New(d).CountKeysNotUnderRoot(ctx, hex.EncodeToString(root[:]))
	if err != nil {
		return fmt.Errorf("keys rotate-root: count library keys: %w", err)
	}
	remaining, rerr := librarykeys.New(d, cfg.Keyring, st).RotateRoot(ctx, *batch)
	if errors.Is(rerr, vault.ErrUnknownRoot) {
		// Its text names the missing root by id.
		return errors.New("keys rotate-root: a library key is wrapped under a root key MEDIAVAULT_KEY_FILE lacks; keep the old root line below the new one until the rotation is done")
	}
	if remaining == nil && rerr != nil {
		return fmt.Errorf("keys rotate-root: %w", rerr)
	}
	for _, b := range before {
		fmt.Fprintf(stdout, "older root key: %d library keys before, %d left\n", b.N, remaining[b.RootKeyID])
	}
	for id, n := range remaining {
		if !slices.ContainsFunc(before, func(b librarykeysdb.CountKeysNotUnderRootRow) bool { return b.RootKeyID == id }) {
			// Wrapped meanwhile by a server still on an older key file.
			fmt.Fprintf(stdout, "older root key: 0 library keys before, %d left\n", n)
		}
	}
	if rerr != nil {
		return fmt.Errorf("keys rotate-root: %w", rerr)
	}
	fmt.Fprintln(stdout, "every library key is wrapped under the current root key; older root lines may now leave the key file")
	return nil
}

// checkKeyDir refuses a directory that others could write to: they could
// replace the key file after it is written.
func checkKeyDir(dir string) error {
	st, err := os.Stat(dir)
	switch {
	case err != nil:
		return err
	case !st.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case st.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s is writable by group or others (mode %04o); use a directory only its owner can write", dir, st.Mode().Perm())
	}
	return nil
}

// writeNewFile creates path with mode 0600 and b, never over an existing
// file or through a symbolic link (O_EXCL refuses both), and syncs the
// file and its directory so a crash leaves the whole key file or none.
func writeNewFile(path string, b []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s exists; keys init never overwrites a key file", path)
	}
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(path)
		}
	}()
	// Whatever the umask.
	if err = f.Chmod(0o600); err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
