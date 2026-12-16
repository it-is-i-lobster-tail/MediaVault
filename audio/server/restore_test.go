package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
)

func TestSnapshotRequiresOfflineRecovery(t *testing.T) {
	f := coretest.New(t, Modules)
	if err := f.App.Backup(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.App.Close()
	live, err := Open(f.Config)
	if err != nil {
		t.Fatalf("backup quarantined live database: %v", err)
	}
	live.Close()
	snaps, err := filepath.Glob(filepath.Join(f.Config.BackupDir, "snapshot-*", "neptone.db"))
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots %v, err %v", snaps, err)
	}
	c := f.Config
	c.StateDir = t.TempDir()
	b, err := os.ReadFile(snaps[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.StateDir, "neptone.db"), b, 0600); err != nil {
		t.Fatal(err)
	}
	blocked := func() {
		t.Helper()
		a, err := Open(c)
		if a != nil {
			a.Close()
		}
		if !errors.Is(err, core.ErrRestoreRequired) {
			t.Fatalf("wanted quarantine, got %v", err)
		}
	}
	blocked()
	// Reuse of the operator key fails inside the recovery transaction.
	if err := RecoverOperator(c, filepath.Join(filepath.Dir(f.Config.StateDir), "enroll")); err == nil {
		t.Fatal("reused operator key")
	}
	blocked()
	cert, fp := coretest.Device(t, "recovered")
	data, err := json.Marshal(core.Enrollment{URI: cert.URIs[0].String(), Fingerprint: fp, AccountID: "operator", Role: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "operator.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = RecoverOperator(c, path); err != nil {
		t.Fatal(err)
	}
	a, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	h := a.Handler()
	if got := f.Req(h, "GET", "/v1/me", "", nil).Code; got != 403 {
		t.Fatalf("old device after restore: %d", got)
	}
	if got := coretest.Serve(h, coretest.Request(cert, "GET", "/v1/admin/status", "", nil)).Code; got != 200 {
		t.Fatalf("new operator after restore: %d", got)
	}
}
