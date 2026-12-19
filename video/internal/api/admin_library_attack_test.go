package api_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// lockedBuf is a log sink the server's goroutines may write concurrently.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func libBody(name, dir string, extra map[string]any) map[string]any {
	m := map[string]any{"name": name, "kind": "movies", "folders": []map[string]string{{"root": "more", "path": dir}}}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// TestAdminLibraryRoutesDeniedToOthers: only an admin creates or renames
// through the video admin routes; a refused call changes nothing.
func TestAdminLibraryRoutesDeniedToOthers(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	bob, alice, admin := e.personas()
	mkdirs(t, e, "D")
	libs := count(t, e, `SELECT COUNT(*) FROM libraries`)
	audits := count(t, e, `SELECT COUNT(*) FROM audit`)
	folders := count(t, e, `SELECT COUNT(*) FROM library_folders`)
	for _, who := range []struct {
		name, tok string
		status    int
		code      string
	}{{"anonymous", "", 401, "unauthenticated"}, {"bob", bob.AccessToken, 403, "forbidden"}, {"alice", alice.AccessToken, 403, "forbidden"}} {
		e.problem(e.do("POST", "/api/v1/admin/libraries", who.tok, libBody("Sneaky", "D", map[string]any{"owner_id": who.name})), who.status, who.code)
		e.problem(e.do("POST", "/api/v1/admin/libraries", who.tok, libBody("Sneaky", "D", nil)), who.status, who.code)
		e.problem(e.do("PATCH", "/api/v1/admin/libraries/"+e.f.Films.ID, who.tok, map[string]any{"name": "Hijacked"}), who.status, who.code)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM libraries`); n != libs {
		t.Errorf("libraries %d -> %d", libs, n)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit`); n != audits {
		t.Errorf("audit rows %d -> %d", audits, n)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM library_folders`); n != folders {
		t.Errorf("folders %d -> %d", folders, n)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM libraries WHERE name = 'Hijacked'`); n != 0 {
		t.Error("a non-admin renamed a library")
	}
	_ = admin
}

// TestAdminCreateLibraryDuplicateSameOwner: the second create of an
// owner's name is a 409 that leaves one row, one audit row and one set of
// folders, and the logs carry neither the name nor a folder path.
func TestAdminCreateLibraryDuplicateSameOwner(t *testing.T) {
	logs := &lockedBuf{}
	keys := newRecordingKeys()
	e := newAdvEnv(t, advOpts{keys: keys, logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	keys.d = e.f.DB
	_, _, admin := e.personas()
	name, dirA, dirB := "D\u00fcpe-\u00ff", "S\u00e9cret-\u00e9A", "S\u00e9cret-\u00e9B"
	mkdirs(t, e, dirA, dirB)
	baseAudits := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`)
	var first apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody(name, dirA, nil)), 201, &first)
	r := e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody(name, dirB, nil))
	e.problem(r, 409, "conflict")
	if n := count(t, e, `SELECT COUNT(*) FROM libraries WHERE name = ?`, name); n != 1 {
		t.Errorf("%d rows of the name", n)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`); n != baseAudits+1 {
		t.Errorf("%d create-library audit rows, want %d", n, baseAudits+1)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM library_folders WHERE path = ?`, dirB); n != 0 {
		t.Error("the refused create left a folder")
	}
	if ens, put := keys.counts(); put != 1 || ens != 1 {
		t.Errorf("Ensure %d, PutObject %d, want 1 and 1 (the loser makes no key and stores no object)", ens, put)
	}
	for _, needle := range []string{dirA, dirB} {
		if strings.Contains(logs.String(), needle) {
			t.Errorf("a log line carries the folder path %q:\n%s", needle, logs.String())
		}
	}
}

// TestAdminCreateLibraryConcurrentSameName: of many creates of one name
// by one owner exactly one wins, and the losers leave no folders, audit
// rows or key objects.
func TestAdminCreateLibraryConcurrentSameName(t *testing.T) {
	keys := newRecordingKeys()
	e := newAdvEnv(t, advOpts{keys: keys})
	keys.d = e.f.DB
	_, _, admin := e.personas()
	const n = 8
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = fmt.Sprintf("Race%d", i)
	}
	mkdirs(t, e, dirs...)
	baseLibs := count(t, e, `SELECT COUNT(*) FROM libraries`)
	baseFolders := count(t, e, `SELECT COUNT(*) FROM library_folders`)
	baseAudits := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`)
	var wg sync.WaitGroup
	statuses := make([]int, n)
	start := make(chan struct{})
	for i := range dirs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			statuses[i] = e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody("Raced", dirs[i], nil)).status
		}()
	}
	close(start)
	wg.Wait()
	ok, conflict := 0, 0
	for _, s := range statuses {
		switch s {
		case 201:
			ok++
		case 409:
			conflict++
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatalf("statuses %v, want one 201 and %d 409", statuses, n-1)
	}
	if got := count(t, e, `SELECT COUNT(*) FROM libraries`); got != baseLibs+1 {
		t.Errorf("libraries %d, want %d", got, baseLibs+1)
	}
	if got := count(t, e, `SELECT COUNT(*) FROM library_folders`); got != baseFolders+1 {
		t.Errorf("folders %d, want %d", got, baseFolders+1)
	}
	if got := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`); got != baseAudits+1 {
		t.Errorf("%d audit rows, want %d", got, baseAudits+1)
	}
	if _, put := keys.counts(); put != 1 {
		t.Errorf("%d key objects stored, want 1", put)
	}
}

// TestAdminRenameLibraryNameRules: a rename onto the owner's own other
// library is a 409 that changes nothing; onto another owner's name it is
// allowed.
func TestAdminRenameLibraryNameRules(t *testing.T) {
	logs := &lockedBuf{}
	e := newAdvEnv(t, advOpts{logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	bob, _, admin := e.personas()
	mkdirs(t, e, "R1", "R2", "R3")
	var a, b, c apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody("Alpha", "R1", nil)), 201, &a)
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody("Beta", "R2", nil)), 201, &b)
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody("Gamma-Bob", "R3", map[string]any{"owner_id": bob.User.ID})), 201, &c)
	audits := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'rename-library'`)
	p := e.problem(e.do("PATCH", "/api/v1/admin/libraries/"+b.ID, admin.AccessToken, map[string]any{"name": "Alpha"}), 409, "conflict")
	if p.Detail != nil && (strings.Contains(*p.Detail, "Bob") || strings.Contains(*p.Detail, bob.User.ID)) {
		t.Errorf("409 detail names another owner: %q", *p.Detail)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM libraries WHERE id = ? AND name = 'Beta'`, b.ID); n != 1 {
		t.Error("a refused rename changed the name")
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'rename-library'`); n != audits {
		t.Error("a refused rename was audited")
	}
	// Another owner's name is free to this owner.
	var got apigen.AdminLibrary
	e.mustJSON(e.do("PATCH", "/api/v1/admin/libraries/"+b.ID, admin.AccessToken, map[string]any{"name": "Gamma-Bob"}), 200, &got)
	if got.Name != "Gamma-Bob" || got.OwnerID != admin.User.ID {
		t.Errorf("renamed %+v", got)
	}
	// A rename to its own name changes nothing and is not audited.
	before := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'rename-library'`)
	e.mustJSON(e.do("PATCH", "/api/v1/admin/libraries/"+b.ID, admin.AccessToken, map[string]any{"name": "Gamma-Bob"}), 200, nil)
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'rename-library'`); n != before {
		t.Error("a rename to the same name was audited")
	}
	_ = a
	if strings.Contains(logs.String(), "R1") || strings.Contains(logs.String(), "R2") {
		t.Errorf("a log line carries a folder path:\n%s", logs.String())
	}
}

// TestAdminLibraryNameValues: the name's rules at the video admin routes
// (1 to 100 characters after trimming, no control or format characters).
func TestAdminLibraryNameValues(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	_, _, admin := e.personas()
	mkdirs(t, e, "N0", "N1", "N2", "N3", "N4", "N5")
	cases := []struct {
		label, name string
		status      int
		stored      string
	}{
		{"empty", "", 400, ""},
		{"spaces only", "   \t ", 400, ""},
		{"newline inside", "a\nb", 400, ""},
		{"nul", "a\x00b", 400, ""},
		{"escape", "a\x1bb", 400, ""},
		{"c1 control", "a\u0085b", 400, ""},
		{"bidi override", "a\u202eb", 400, ""},
		{"zero width space", "a\u200bb", 400, ""},
		{"bom", "\ufeffab", 400, ""},
		{"101 runes", strings.Repeat("\u00e9", 101), 400, ""},
		{"100 runes", strings.Repeat("\u00e9", 100), 201, strings.Repeat("\u00e9", 100)},
		{"zero width joiner", "a\u200db", 201, "a\u200db"},
		{"trimmed", "  Padded  ", 201, "Padded"},
	}
	for i, c := range cases {
		dir := fmt.Sprintf("N%d", i%6)
		if c.status == 201 {
			mkdirs(t, e, dir)
		}
		r := e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody(c.name, dir, nil))
		if r.status != c.status {
			t.Errorf("%s: create %d, want %d: %.200s", c.label, r.status, c.status, r.body)
			continue
		}
		if c.status == 400 {
			if p := e.problem(r, 400, "invalid_request"); p.Detail != nil && strings.TrimSpace(c.name) != "" && strings.Contains(*p.Detail, strings.TrimSpace(c.name)) {
				t.Errorf("%s: the 400 echoes the name: %q", c.label, *p.Detail)
			}
			continue
		}
		var l apigen.AdminLibrary
		e.mustJSON(r, 201, &l)
		if l.Name != c.stored {
			t.Errorf("%s: stored %q, want %q", c.label, l.Name, c.stored)
		}
		// The same rules hold for a rename.
		for _, bad := range []string{"", "x\u202ey", strings.Repeat("z", 101)} {
			e.problem(e.do("PATCH", "/api/v1/admin/libraries/"+l.ID, admin.AccessToken, map[string]any{"name": bad}), 400, "invalid_request")
		}
	}
}

// TestAdminLibraryOthersNotGiven: a second admin who neither owns nor was
// given a library sees its name, kind and owner in the admin routes (the
// documented admin metadata) but not through the browse routes.
func TestAdminLibraryOthersNotGiven(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	_, _, admin := e.personas()
	mkdirs(t, e, "Priv")
	var mine apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, libBody("Private", "Priv", nil)), 201, &mine)
	admin2 := e.signIn("sub-admin2", "Admin Two", "")
	yes := true
	if _, err := e.auth.UpdateUser(t.Context(), admin2.User.ID, auth.UserPatch{IsAdmin: &yes}); err != nil {
		t.Fatal(err)
	}
	var lst apigen.AdminLibraryPage
	e.mustJSON(e.do("GET", "/api/v1/admin/libraries", admin2.AccessToken, nil), 200, &lst)
	found := false
	for _, l := range lst.Items {
		if l.ID == mine.ID {
			found = l.OwnerID == admin.User.ID && l.OwnerName == "Admin"
		}
	}
	if !found {
		t.Error("the admin list does not show the library with its owner")
	}
	var browse struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	r := e.do("GET", "/api/v1/libraries", admin2.AccessToken, nil)
	e.mustJSON(r, 200, &browse)
	for _, l := range browse.Items {
		if l.ID == mine.ID {
			t.Error("browse lists a library the second admin neither owns nor was given")
		}
	}
	e.problem(e.do("GET", "/api/v1/libraries/"+mine.ID, admin2.AccessToken, nil), 404, "not_found")
}
