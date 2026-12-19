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
	"strconv"
	"testing"
)

// binPath is the mediavault binary built once for the run, in runDir,
// which also holds every harness's directories.
var binPath, runDir string

const (
	runDirPrefix = "mediavault-edgetest-"
	// ownerFile in runDir holds the test binary's pid, so a later run can
	// tell a dead run's directory from a live one's.
	ownerFile = "owner.pid"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}
	tmp, err := os.MkdirTemp("", runDirPrefix)
	if err == nil {
		err = os.WriteFile(filepath.Join(tmp, ownerFile), []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "edgetest:", err)
		os.Exit(1)
	}
	runDir = tmp
	removeStaleRuns(tmp)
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
