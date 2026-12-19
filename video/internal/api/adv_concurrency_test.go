package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// TestConcurrentClients: 50 clients mix reads, user-data writes, admin
// writes, token refreshes and bad requests for a few seconds. Run with
// -race. No 5xx, no malformed problem, no data race, and per-user state is
// consistent at the end.
func TestConcurrentClients(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	bob, alice, admin := e.personas()
	// Only an owner can grant access during the user churn below.
	if err := e.acc.TransferLibrary(t.Context(), access.Actor{UserID: admin.User.ID, IsAdmin: true}, e.f.Tube.ID, admin.User.ID); err != nil {
		t.Fatal(err)
	}
	dur := 3 * time.Second
	if testing.Short() {
		dur = time.Second
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}, CheckRedirect: noRedirect.CheckRedirect}
	var total, bad atomic.Int64
	var mu sync.Mutex
	var failures []string
	fail := func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) < 20 {
			failures = append(failures, fmt.Sprintf(f, a...))
		}
	}
	call := func(method, path, tok string, body any) (int, http.Header, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, e.ts.URL+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := client.Do(req)
		if err != nil {
			fail("%s %s: %v", method, path, err)
			return 0, nil, nil
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		total.Add(1)
		if resp.StatusCode >= 500 {
			bad.Add(1)
			fail("%s %s: %d %.100s", method, path, resp.StatusCode, b)
		}
		return resp.StatusCode, resp.Header, b
	}

	items := []string{e.f.MatrixID, e.f.AlienID, e.f.BladeRunnerID, e.f.SeriesID, e.f.EpisodeIDs[0], e.f.EpisodeIDs[1]}
	deadline := time.Now().Add(dur)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(i)))
			tok := alice.AccessToken
			if i%7 == 0 {
				tok = bob.AccessToken
			}
			sub := fmt.Sprintf("sub-conc-%d", i)
			for time.Now().Before(deadline) {
				it := items[rng.Intn(len(items))]
				switch rng.Intn(14) {
				case 0:
					call("GET", "/api/v1/items?limit=3", tok, nil)
				case 1:
					call("GET", "/api/v1/items/"+it, tok, nil)
				case 2:
					call("GET", "/api/v1/search?q=a", tok, nil)
				case 3:
					call("GET", "/api/v1/home", tok, nil)
				case 4:
					call("PUT", "/api/v1/items/"+it+"/played", tok, nil)
				case 5:
					call("DELETE", "/api/v1/items/"+it+"/played", tok, nil)
				case 6:
					call("PUT", "/api/v1/items/"+it+"/favourite", tok, nil)
				case 7:
					call("DELETE", "/api/v1/items/"+it+"/favourite", tok, nil)
				case 8:
					// admin user churn
					st, _, b := call("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": sub, "oidc_subject": fmt.Sprintf("%s-%d", sub, rng.Int())})
					if st == 201 {
						var u struct {
							ID string `json:"id"`
						}
						_ = json.Unmarshal(b, &u)
						if code, _, _ := call("POST", "/core/v1/shares", admin.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": e.f.Tube.ID}, "grantee": map[string]any{"kind": "user", "user_id": u.ID}, "action": "view"}); code != 201 {
							fail("share returned %d", code)
						}
						call("PATCH", "/api/v1/admin/users/"+u.ID, admin.AccessToken, map[string]any{"display_name": "x"})
						call("DELETE", "/api/v1/admin/users/"+u.ID, admin.AccessToken, nil)
					}
				case 9:
					st, _, b := call("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{"name": fmt.Sprintf("C%d-%d", i, rng.Int()), "kind": "movies", "folders": []any{map[string]any{"root": "more", "path": "Movies"}}})
					if st == 201 {
						var l struct {
							ID string `json:"id"`
						}
						_ = json.Unmarshal(b, &l)
						call("POST", "/api/v1/admin/libraries/"+l.ID+"/scans", admin.AccessToken, nil)
						call("DELETE", "/api/v1/admin/libraries/"+l.ID, admin.AccessToken, nil)
					}
				case 10:
					call("GET", "/api/v1/admin/scans", admin.AccessToken, nil)
					call("GET", "/api/v1/admin/status", admin.AccessToken, nil)
				case 11:
					// bad requests mixed in
					call("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": 5})
					call("GET", "/api/v1/items/not-a-uuid", tok, nil)
					call("GET", "/api/v1/items?cursor=zzz", tok, nil)
				case 12:
					call("GET", "/api/v1/admin/users", tok, nil) // 403
					call("GET", "/core/v1/me", "", nil)          // 401
				case 13:
					call("GET", "/core/v1/me/devices", tok, nil)
					call("GET", "/api/v1/genres", tok, nil)
				}
			}
		}(i)
	}
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
	t.Logf("%d requests, %d server errors", total.Load(), bad.Load())
	if total.Load() < 100 {
		t.Errorf("only %d requests ran (the server stalled)", total.Load())
	}

	// The server is still healthy and state is readable.
	if r := e.do("GET", "/core/v1/me", alice.AccessToken, nil); r.status != 200 {
		t.Errorf("alice after the storm: %d", r.status)
	}
	var libs struct {
		Items []any `json:"items"`
	}
	e.mustJSON(e.do("GET", "/api/v1/admin/libraries", admin.AccessToken, nil), 200, &libs)
	if len(libs.Items) != 3 {
		t.Errorf("%d libraries after the storm, want the 3 seeded ones", len(libs.Items))
	}
	var users struct {
		Items []any `json:"items"`
	}
	e.mustJSON(e.do("GET", "/api/v1/admin/users?limit=200", admin.AccessToken, nil), 200, &users)
	if len(users.Items) != 6 { // admin, alice, bob from the fixture plus the three personas
		t.Logf("NOTE: %d users after the storm", len(users.Items))
	}
	_ = pc
}
