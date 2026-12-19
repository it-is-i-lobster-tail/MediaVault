package api_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// failingKeys refuses to store a key's object, as an object store that is
// down would.
type failingKeys struct{}

func (failingKeys) Ensure(context.Context, *sql.Tx, string) error { return nil }

func (failingKeys) PutObject(context.Context, string) error {
	return errors.New("object store down")
}

// TestCreateLibraryKeyObjectFailure: a library whose key object could not
// be stored is still created (201); the failure is logged with the
// library's id, never its name.
func TestCreateLibraryKeyObjectFailure(t *testing.T) {
	buf := &xSyncBuf{}
	e := newAdvEnv(t, advOpts{limits: noLimits(), keys: failingKeys{}, logger: slog.New(slog.NewJSONHandler(buf, nil))})
	_, _, admin := e.personas()
	const name = "A Very Private Library Name"
	var lib struct{ ID string }
	e.mustJSON(e.do("POST", "/core/v1/libraries", admin.AccessToken, map[string]any{"name": name, "kind": "music"}), 201, &lib)
	logs := buf.String()
	if !strings.Contains(logs, lib.ID) || !strings.Contains(logs, "key object") {
		t.Errorf("the failure is not logged: %s", logs)
	}
	if strings.Contains(logs, name) {
		t.Errorf("the log names the library: %s", logs)
	}
}
