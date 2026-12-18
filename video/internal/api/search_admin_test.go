package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/ctl"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestSearchIndexStatusAndRebuild: an admin sees the video index's status,
// and a rebuild runs in the background while searches keep answering from
// the old content.
func TestSearchIndexStatusAndRebuild(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, admin := e.personas()
	librarytest.CatchUpSearch(t, e.f.Store)

	var list apigen.SearchIndexList
	e.mustJSON(e.do("GET", "/api/v1/admin/search-indexes", admin.AccessToken, nil), 200, &list)
	if len(list.Indexes) != 1 {
		t.Fatalf("indexes: %+v", list.Indexes)
	}
	before := list.Indexes[0]
	if before.Index != "video" || before.State != apigen.SearchIndexStateReady || !before.Ready || before.Documents == 0 || before.Bytes <= 0 || before.BuiltAt == nil || before.LastError != nil {
		t.Fatalf("status before the rebuild: %+v", before)
	}
	builtBefore := *before.BuiltAt

	e.problem(e.do("POST", "/api/v1/admin/search-indexes/music/rebuild", admin.AccessToken, nil), 404, "not_found")

	// Searches run throughout the rebuild; every one must find the film.
	var stop atomic.Bool
	var wg sync.WaitGroup
	var searches, failures atomic.Int64
	var firstFailure atomic.Value
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/search?q=matrix", nil)
				req.Header.Set("Authorization", "Bearer "+alice.AccessToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					failures.Add(1)
					firstFailure.CompareAndSwap(nil, err.Error())
					continue
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				searches.Add(1)
				if resp.StatusCode != 200 || !strings.Contains(string(b), e.f.MatrixID) {
					failures.Add(1)
					firstFailure.CompareAndSwap(nil, string(b))
				}
			}
		})
	}
	for searches.Load() < 5 {
		time.Sleep(time.Millisecond)
	}
	// built_at is in milliseconds: let one pass so the new build's differs.
	time.Sleep(5 * time.Millisecond)
	var accepted apigen.SearchIndexStatus
	e.mustJSON(e.do("POST", "/api/v1/admin/search-indexes/video/rebuild", admin.AccessToken, nil), 202, &accepted)
	if accepted.Index != "video" || !accepted.Ready {
		t.Errorf("202 body: %+v", accepted)
	}
	var after apigen.SearchIndexStatus
	for deadline := time.Now().Add(time.Minute); ; {
		var now apigen.SearchIndexList
		e.mustJSON(e.do("GET", "/api/v1/admin/search-indexes", admin.AccessToken, nil), 200, &now)
		after = now.Indexes[0]
		if after.BuiltAt != nil && *after.BuiltAt > builtBefore && after.State == apigen.SearchIndexStateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no new build: built_at %d before, now %d: %+v", builtBefore, *after.BuiltAt, after)
		}
		time.Sleep(5 * time.Millisecond)
	}
	n := searches.Load()
	for searches.Load() < n+5 {
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	if f := failures.Load(); f > 0 {
		t.Errorf("%d of %d searches failed during the rebuild; first: %v", f, searches.Load(), firstFailure.Load())
	}
	if after.Documents != before.Documents {
		t.Errorf("documents %d after the rebuild, %d before", after.Documents, before.Documents)
	}
}

// TestCtlAdminSearch: `mediavaultctl admin search status` and `rebuild`.
func TestCtlAdminSearch(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.personas()
	librarytest.CatchUpSearch(t, e.f.Store)
	cfgDir := t.TempDir()
	browser := func(authURL string) error {
		cb, err := e.is.Authorize(authURL)
		if err != nil {
			return err
		}
		resp, err := noRedirect.Get(cb.String())
		if err != nil {
			return err
		}
		resp.Body.Close()
		resp, err = http.Get(resp.Header.Get("Location"))
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		env := ctl.Env{Stdout: &out, Stderr: &errb, ConfigDir: cfgDir, OpenBrowser: browser, Getenv: func(string) string { return "" }}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		code := ctl.Run(ctx, append([]string{"--server", e.ts.URL}, args...), env)
		return code, out.String(), errb.String()
	}
	e.is.SetIdentity(map[string]any{"sub": "sub-admin", "name": "Admin"})
	if code, out, errOut := run("login", "--device-name", "search"); code != 0 {
		t.Fatalf("login: exit %d\n%s\n%s", code, out, errOut)
	}

	code, out, errOut := run("admin", "search", "status")
	if code != 0 || !strings.Contains(out, "INDEX") || !strings.Contains(out, "video") || !strings.Contains(out, "ready") {
		t.Fatalf("status: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = run("--json", "admin", "search", "status")
	var list apigen.SearchIndexList
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list.Indexes) != 1 || list.Indexes[0].BuiltAt == nil {
		t.Fatalf("status --json: exit %d\n%s\n%s", code, out, errOut)
	}
	before := *list.Indexes[0].BuiltAt
	time.Sleep(5 * time.Millisecond)
	code, out, errOut = run("--json", "admin", "search", "rebuild", "--wait", "--interval", "10ms")
	var after apigen.SearchIndexStatus
	if code != 0 || json.Unmarshal([]byte(out), &after) != nil || after.BuiltAt == nil || *after.BuiltAt <= before || after.State != apigen.SearchIndexStateReady {
		t.Fatalf("rebuild --wait: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = run("admin", "search", "rebuild", "video")
	if code != 0 || !strings.Contains(out, "Rebuilding video") {
		t.Fatalf("rebuild: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = run("admin", "search", "rebuild", "music")
	if code == 0 || !strings.Contains(errOut, "not_found") {
		t.Fatalf("rebuild music: exit %d\n%s\n%s", code, out, errOut)
	}
}
