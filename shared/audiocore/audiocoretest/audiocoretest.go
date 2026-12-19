// Package coretest builds an audio core on a fresh test database (SQLite,
// or Postgres when the suite runs against one) with signed-in callers for
// module tests.
package audiocoretest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accessdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Caller is a signed-in device: Token is its access token.
type Caller struct {
	Token, UserID, DeviceID string
	Admin                   bool
}

// Fixture is an open App with the "demo" library and an admin.
type Fixture struct {
	App     *audiocore.App
	Config  audiocore.Config
	DB      *sql.DB
	Admin   *Caller
	Modules func() []audiocore.Module

	mu      sync.Mutex
	callers map[string]*Caller // by token
}

// New opens a fresh database and the App on it. mods returns new module
// instances; it is called for every Open.
func New(t testing.TB, mods func() []audiocore.Module) *Fixture {
	t.Helper()
	d := t.TempDir()
	c := audiocore.Config{StateDir: d + "/state", ExchangeDir: d + "/exchange", ScratchDir: d + "/scratch", MediaRoots: map[string]string{"demo": d + "/media"},
		SyncCursorKey: SyncCursorKey(t, vault.GenerateKeyFile())}
	for _, p := range []string{c.StateDir, c.ExchangeDir, c.ScratchDir, c.MediaRoots["demo"]} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.WriteFile(c.MediaRoots["demo"]+"/.mediavault-library", []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
	database, e := db.OpenTest(context.Background(), d+"/state/mediavault.db")
	if e != nil {
		t.Fatal(e)
	}
	kind := "audiobooks"
	if ms := mods(); len(ms) == 1 {
		switch ms[0].Name() {
		case "music":
			kind = "music"
		case "podcast":
			kind = "podcasts"
		}
	}
	SeedLibrary(t, database, "demo", kind, c.MediaRoots["demo"])
	databases.Store(c.StateDir, database)
	t.Cleanup(func() { databases.Delete(c.StateDir); database.Close() })
	f := &Fixture{Config: c, DB: database, Modules: mods, callers: map[string]*Caller{}}
	f.Open(t)
	if same, e := audiocore.Open(c, database, accesstest.Service(database), Quiet(), mods()...); e == nil {
		same.Close()
		t.Fatal("accepted a second server on the state directory")
	}
	f.Admin = f.SignIn(t, "admin-device", "admin")
	return f
}

var databases sync.Map // state directory -> *sql.DB

// DB is the database of the fixture that made c, for tests that open an
// App from a configuration themselves.
func DB(c audiocore.Config) *sql.DB {
	d, _ := databases.Load(c.StateDir)
	return d.(*sql.DB)
}

// Open opens Config with fresh modules as the fixture's App and closes it
// at cleanup.
func (f *Fixture) Open(t testing.TB) *audiocore.App {
	t.Helper()
	a, e := audiocore.Open(f.Config, f.DB, accesstest.Service(f.DB), Quiet(), f.Modules()...)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(a.Close)
	f.App = a
	return a
}

// SyncCursorKey is the sync-cursor key of the key file keyFile, as the
// server derives it.
func SyncCursorKey(t testing.TB, keyFile []byte) vault.Key {
	t.Helper()
	kr, e := vault.ParseKeyFile(keyFile)
	if e != nil {
		t.Fatal(e)
	}
	k, e := kr.SyncCursorKey()
	if e != nil {
		t.Fatal(e)
	}
	return k
}

// Quiet discards logs.
func Quiet() *slog.Logger { return logging.Discard() }

// SignIn makes the user (an admin when its id is "admin") if it does not
// exist, gives it a device called name with a session, and returns the
// caller. Its token is the one Check accepts.
func (f *Fixture) SignIn(t testing.TB, name, user string) *Caller {
	t.Helper()
	c := &Caller{Token: "token-" + audiocore.NewID(), UserID: user, DeviceID: audiocore.NewID(), Admin: user == "admin"}
	now := time.Now().UnixMilli()
	ctx := context.Background()
	hash := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	admin := 0
	if c.Admin {
		admin = 1
	}
	if e := db.Tx(ctx, f.DB, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `INSERT INTO users(id,display_name,is_admin,created_at,updated_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, user, user, admin, now, now); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO devices(id,user_id,name,platform,created_at,last_seen_at) VALUES(?,?,?,'other',?,?)`, c.DeviceID, user, name, now, now); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO sessions(id,device_id,user_id,access_hash,access_expires_at,refresh_hash,refresh_expires_at,created_at,rotated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			audiocore.NewID(), c.DeviceID, user, hash(c.Token), now+900_000, hash("refresh-"+c.Token), now+86_400_000, now, now)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	f.mu.Lock()
	f.callers[c.Token] = c
	f.mu.Unlock()
	return c
}

// Enroll signs a device in for the user account and returns the caller and
// its device id.
func (f *Fixture) Enroll(t testing.TB, _ http.Handler, name, account string) (*Caller, string) {
	t.Helper()
	c := f.SignIn(t, name, account)
	return c, c.DeviceID
}

// SignOut ends the caller's session as the account directory would: the
// modules drop what the device holds, its streams end and its token stops
// working.
func (f *Fixture) SignOut(t testing.TB, c *Caller) {
	t.Helper()
	ctx := context.Background()
	var after func()
	if e := db.Tx(ctx, f.DB, func(tx *sql.Tx) error {
		var id string
		if e := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE device_id=?`, c.DeviceID).Scan(&id); e != nil {
			return e
		}
		var e error
		if after, e = f.App.SessionsEnding(ctx, tx, []string{id}); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, id)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	f.mu.Lock()
	delete(f.callers, c.Token)
	f.mu.Unlock()
	after()
}

// Check is the fixture's account directory: it accepts the tokens of the
// callers it signed in.
func (f *Fixture) Check(_ context.Context, token string) (audiocore.TokenOwner, error) {
	f.mu.Lock()
	c := f.callers[token]
	f.mu.Unlock()
	if c == nil {
		return audiocore.TokenOwner{}, audiocore.ErrTokenInvalid
	}
	return audiocore.TokenOwner{UserID: c.UserID, DeviceID: c.DeviceID, Admin: c.Admin}, nil
}

// Handler is the App's API behind the fixture's Check.
func (f *Fixture) Handler() http.Handler { return f.App.Handler(f.Check) }

// Request builds a request carrying the caller's access token (none for nil).
func Request(c *Caller, method, path, body string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if c != nil {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// Req serves a request as the admin.
func (f *Fixture) Req(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	return Serve(h, Request(f.Admin, method, path, body, headers))
}

// Serve records h's response to r.
func Serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// On is a fixture for a configuration and database the caller prepared;
// the caller sets App once it has opened one.
func On(c audiocore.Config, d *sql.DB) *Fixture {
	return &Fixture{Config: c, DB: d, callers: map[string]*Caller{}}
}

// FailingTrigger returns the statements that make and drop a trigger named
// name which fails every write matching on ("BEFORE INSERT ON t", or
// "BEFORE UPDATE OF c ON t") and, if not empty, the row condition when,
// with the error msg: a simulated storage failure, on either database.
func FailingTrigger(d *sql.DB, name, on, when, msg string) (create, drop []string) {
	table := on[strings.LastIndex(on, " ")+1:]
	if db.DialectOf(d) == db.Postgres {
		if when != "" {
			when = " WHEN (" + when + ")"
		}
		return []string{
				"CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '" + msg + "'; END $$",
				"CREATE TRIGGER " + name + " " + on + " FOR EACH ROW" + when + " EXECUTE FUNCTION " + name + "()",
			}, []string{
				"DROP TRIGGER " + name + " ON " + table,
				"DROP FUNCTION " + name,
			}
	}
	if when != "" {
		when = " WHEN " + when
	}
	return []string{"CREATE TRIGGER " + name + " " + on + when + " BEGIN SELECT RAISE(ABORT,'" + msg + "'); END"}, []string{"DROP TRIGGER " + name}
}

// SeedLibrary uses a stable fixture id so published manifests can name it.
func SeedLibrary(t testing.TB, d *sql.DB, id, kind, dir string) {
	t.Helper()
	ctx := context.Background()
	if e := db.Tx(ctx, d, func(tx *sql.Tx) error {
		if e := accesstest.InsertOwner(ctx, tx); e != nil {
			return e
		}
		if e := accessdb.New(tx).InsertLibrary(ctx, accessdb.InsertLibraryParams{ID: id, Name: id, Kind: kind, OwnerID: accesstest.OwnerID, SourceMode: "vault"}); e != nil {
			return e
		}
		if dir == "" || kind == "podcasts" {
			return nil
		}
		marker, e := os.ReadFile(dir + "/.mediavault-library")
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO library_folders(id,library_id,root,path,marker) VALUES(?,?,?,'.',?)", db.NewID(), id, id, base64.StdEncoding.EncodeToString(marker))
		return e
	}); e != nil {
		t.Fatal(e)
	}
}
func (f *Fixture) Share(t testing.TB, user string, libs ...string) {
	t.Helper()
	a := f.App.Access
	ctx := context.Background()
	owner := access.Actor{UserID: accesstest.OwnerID}
	old, e := a.ListShares(ctx, owner, access.ShareFilter{GranteeID: user})
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range old {
		if e = a.Revoke(ctx, owner, s.ID); e != nil {
			t.Fatal(e)
		}
	}
	for _, lib := range libs {
		if _, e := a.Share(ctx, owner, access.ShareInput{Kind: access.KindLibrary, ResourceID: lib, GranteeID: user, Action: access.Download}); e != nil {
			t.Fatal(e)
		}
	}
}

func Principal(t testing.TB, a *audiocore.App, user string) audiocore.Principal {
	t.Helper()
	sc, e := a.Access.For(context.Background(), user, 0)
	if e != nil {
		t.Fatal(e)
	}
	return audiocore.Principal{AccountID: user, Scope: sc}
}
