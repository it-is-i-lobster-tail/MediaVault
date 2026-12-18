package servercmd

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

const keysInitLine = "keys init --out PATH"

// keysCmd is `keys init`: the only way a key file comes into being. serve
// never makes one, so a server pointed at a missing file stops instead of
// starting under keys nothing else holds.
func keysCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "init" {
		return usageError{msg: "keys: want init; usage: " + prog + " " + keysInitLine}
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
