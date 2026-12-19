package server

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// seedKeyedLibrary makes a library with a key wrapped under keyFile's
// first root, in the database env names, and returns its id and a
// function that reads the k/ object it should have (ErrNotFound when
// absent). The object is not written.
func seedKeyedLibrary(t *testing.T, e keyEnv, keyFile string) string {
	t.Helper()
	ctx := context.Background()
	e.env["MEDIAVAULT_KEY_FILE"] = keyFile
	cfg, err := config.LoadServer(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	d, err := OpenDB(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, err := OpenStore(cfg.Store)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(st)
	keys := librarykeys.New(d, cfg.Keyring, st)
	// The key row only: the k/ object is left unwritten, as a crash
	// between the create's commit and its object write leaves it.
	lib, err := accesstest.CreateLibraryWith(ctx, d, rowOnly{keys}, db.NewID(), "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	return lib.ID
}

// rowOnly makes a library's key row and skips its object.
type rowOnly struct{ *librarykeys.Keys }

func (rowOnly) PutObject(context.Context, string) error { return nil }

func usePostgresIfSet(t *testing.T, e keyEnv) {
	t.Helper()
	if db.TestPostgresURL() == "" {
		return
	}
	dsn, drop, err := db.NewTestPostgresSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(drop)
	file := e.put(t, "pg-url", []byte(dsn), 0o600)
	e.env["MEDIAVAULT_DATABASE"], e.env["MEDIAVAULT_POSTGRES_URL_FILE"] = "postgres", file
}

func startEnv(t *testing.T) keyEnv {
	e := newKeyEnv(t)
	e.env["MEDIAVAULT_MEDIA_URL"] = "http://127.0.0.1:1"
	e.env["MEDIAVAULT_VIDEO_WATCH"] = "off"
	usePostgresIfSet(t, e)
	return e
}

// TestStartWritesAMissingKeyObject: a library key whose k/ object a
// crash left unwritten is written before the server serves.
func TestStartWritesAMissingKeyObject(t *testing.T) {
	e := startEnv(t)
	kf := testKeyFile(t)
	id := seedKeyedLibrary(t, e, kf)
	obj := filepath.Join(e.base, "store", "k", id, "1")
	if _, err := os.Stat(obj); err == nil {
		t.Fatal("the object exists before Start")
	}
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := Start(ctx, cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); s.Close(context.Background()) }()
	if _, err := s.Store().Head(ctx, "k/"+id+"/1"); err != nil {
		t.Fatalf("the key object was not written: %v", err)
	}
}

// TestStartStoreFailureComesBeforeSync: with a store that refuses and a
// key file that lacks a root some library key needs, the store's line
// is the one reported, and the library's key object is not written.
func TestStartStoreFailureComesBeforeSync(t *testing.T) {
	e := startEnv(t)
	id := seedKeyedLibrary(t, e, testKeyFile(t))
	other := testKeyFile(t) // another root: Sync would refuse it

	srv := refusingS3(t, 403, "SignatureDoesNotMatch", time.Time{})
	e.env["MEDIAVAULT_KEY_FILE"] = other
	e.env["MEDIAVAULT_STORE"] = "s3"
	delete(e.env, "MEDIAVAULT_STORE_DIR")
	e.env["MEDIAVAULT_S3_ENDPOINT"] = srv.URL
	e.env["MEDIAVAULT_S3_REGION"] = "garage"
	e.env["MEDIAVAULT_S3_BUCKET"] = "bucket-xyz"
	for _, k := range []string{"ACCESS", "SECRET"} {
		e.env["MEDIAVAULT_S3_"+k+"_KEY_FILE"] = e.put(t, k, []byte("key-"+k+"\n"), 0o600)
	}
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Start(context.Background(), cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
	lines := logging.Lines(err)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "MEDIAVAULT_S3_SECRET_KEY_FILE: ") {
		t.Fatalf("want the store's line, got %q", lines)
	}
	if _, err := os.Stat(filepath.Join(e.base, "store", "k", id)); err == nil {
		t.Fatal("a key object was written though the check failed")
	}
}
