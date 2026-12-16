package core_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
)

type stepModule struct{ sql string }

func (m stepModule) Name() string { return "step" }
func (m stepModule) Migrations() []core.Migration {
	return []core.Migration{{Version: 1, Name: "step", SQL: m.sql}}
}
func (stepModule) Open(*core.App) error  { return nil }
func (stepModule) Register(*core.Router) {}

// Initialize commits the schema and the bootstrap rows together; a failure in
// either leaves no database file behind and a retry succeeds.
func TestInitializeIsAtomic(t *testing.T) {
	d := t.TempDir()
	c := core.Config{StateDir: d + "/state", Libraries: map[string]string{"demo": d + "/media"}, BootstrapFile: d + "/enroll"}
	if e := os.Mkdir(c.StateDir, 0700); e != nil {
		t.Fatal(e)
	}
	cert, fp := coretest.Device(t, "operator")
	b, _ := json.Marshal(core.Enrollment{URI: cert.URIs[0].String(), AccountID: "operator", Role: "operator", Fingerprint: fp})
	if e := os.WriteFile(c.BootstrapFile, b, 0600); e != nil {
		t.Fatal(e)
	}
	db := filepath.Join(c.StateDir, "neptone.db")
	for name, sql := range map[string]string{
		"migration fails": "INSERT INTO missing VALUES(1)",
		"bootstrap fails": "CREATE TRIGGER refuse BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT,'refused'); END",
	} {
		if e := core.Initialize(c, stepModule{sql}); e == nil {
			t.Fatalf("%s: initialized", name)
		}
		if _, e := os.Stat(db); !os.IsNotExist(e) {
			t.Fatalf("%s: database left behind: %v", name, e)
		}
	}
	if e := core.Initialize(c, stepModule{"CREATE TABLE step_t(x)"}); e != nil {
		t.Fatal(e)
	}
	c.BootstrapFile = ""
	a, e := core.Open(c, stepModule{"CREATE TABLE step_t(x)"})
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	var n int
	if e = a.Read().QueryRow("SELECT (SELECT count(*) FROM devices)+(SELECT count(*) FROM audit)+(SELECT count(*) FROM step_t)").Scan(&n); e != nil || n != 2 {
		t.Fatalf("rows %d %v", n, e)
	}
}
