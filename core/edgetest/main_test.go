// Package edgetest runs a core and an edge as two processes of the
// shipped mediavault binary, with the front doors played in the test
// process: the core's two binds (main and edge) and the edge machine's
// SNI split. The edge gates (disk, removal, services off, search,
// serving) are written on this harness. Skipped with -short; on Postgres
// when MEDIAVAULT_TEST_POSTGRES_URL is set.
package edgetest

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// binPath is the mediavault binary built once for the run.
var binPath string

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}
	tmp, err := os.MkdirTemp("", "mediavault-edgetest-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "edgetest:", err)
		os.Exit(1)
	}
	code := func() int {
		binPath = filepath.Join(tmp, "mediavault")
		wd, _ := os.Getwd() // core/edgetest
		build := exec.Command("go", "build", "-o", binPath, "./core/cmd/mediavault")
		build.Dir = filepath.Join(wd, "..", "..")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "edgetest: go build: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}()
	os.RemoveAll(tmp)
	os.Exit(code)
}
