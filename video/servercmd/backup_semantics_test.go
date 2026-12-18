package servercmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpExitsZero(t *testing.T) {
	for _, args := range [][]string{{"backup", "--help"}, {"backup", "-h"}, {"serve", "-h"}} {
		stdout, stderr, code := runCmd(map[string]string{}, args...)
		if code != 0 {
			t.Errorf("%v: exit %d", args, code)
		}
		if !strings.Contains(stdout+stderr, "usage: mediavault-video "+args[0]) {
			t.Errorf("%v: no usage: %q %q", args, stdout, stderr)
		}
	}
	// A real flag mistake is still a usage error.
	if _, _, code := runCmd(map[string]string{}, "backup", "--nope"); code != 2 {
		t.Errorf("unknown flag: exit %d", code)
	}
}

// Existing backups with later times than this run's: the run succeeds,
// keeps them and its own, and warns on stderr.
func TestBackupWarnsAboutLaterBackups(t *testing.T) {
	data := x5Data(t, 1)
	out := t.TempDir()
	later := "mediavault-29991231T235959Z.db"
	if err := os.WriteFile(filepath.Join(out, later), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": data}, "backup", "--out", out, "--keep", "1")
	if code != 0 {
		t.Fatalf("exit %d %q %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "warning") || !strings.Contains(stderr, "later time") {
		t.Errorf("no warning: %q", stderr)
	}
	if _, err := os.Stat(filepath.Join(out, later)); err != nil {
		t.Errorf("the later backup was pruned: %v", err)
	}
	if len(x5Dbs(t, out)) != 2 {
		t.Errorf("backups: %v", x5Dbs(t, out))
	}
}
