package api_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

type sqlTx = sql.Tx

func authPatch(disabled *bool) auth.UserPatch { return auth.UserPatch{Disabled: disabled} }

// x2EndWays are every way an auth session ends. Each returns the device
// token to use for the second sign-in where relevant.
type x2EndWay struct {
	name string
	end  func(e *env, tk tokens, admin tokens)
}

func x2EndWays() []x2EndWay {
	return []x2EndWay{
		{"sign-out", func(e *env, tk tokens, _ tokens) {
			if r := e.do("POST", "/api/v1/auth/sign-out", tk.AccessToken, nil); r.status != 204 {
				e.t.Fatalf("sign-out: %d %s", r.status, r.body)
			}
		}},
		{"refresh-reuse", func(e *env, tk tokens, _ tokens) {
			r1 := e.do("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": tk.RefreshToken})
			if r1.status != 200 {
				e.t.Fatalf("first refresh: %d %s", r1.status, r1.body)
			}
			r2 := e.do("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": tk.RefreshToken})
			if r2.status != 401 {
				e.t.Fatalf("reused refresh: %d %s", r2.status, r2.body)
			}
		}},
		{"device-revoke", func(e *env, tk tokens, _ tokens) {
			if r := e.do("DELETE", "/api/v1/me/devices/"+tk.Device.ID, tk.AccessToken, nil); r.status != 204 {
				e.t.Fatalf("revoke: %d %s", r.status, r.body)
			}
		}},
		{"admin-device-revoke", func(e *env, tk tokens, admin tokens) {
			if r := e.do("DELETE", "/api/v1/admin/devices/"+tk.Device.ID, admin.AccessToken, nil); r.status != 204 {
				e.t.Fatalf("admin revoke: %d %s", r.status, r.body)
			}
		}},
		{"replaced-by-new-sign-in", func(e *env, tk tokens, _ tokens) {
			e.signIn("sub-alice", "Alice", tk.Device.ID)
		}},
		{"user-disabled", func(e *env, tk tokens, _ tokens) {
			yes := true
			if _, err := e.auth.UpdateUser(context.Background(), tk.User.ID, authPatch(&yes)); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"user-deleted", func(e *env, tk tokens, _ tokens) {
			if err := e.auth.DeleteUser(context.Background(), tk.User.ID); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"expiry-purge", func(e *env, tk tokens, _ tokens) {
			if _, err := e.f.DB.Exec(`UPDATE sessions SET refresh_expires_at = 1 WHERE device_id = ?`, tk.Device.ID); err != nil {
				e.t.Fatal(err)
			}
			if err := e.auth.Purge(context.Background()); err != nil {
				e.t.Fatal(err)
			}
		}},
	}
}

// TestX2EveryAuthEndEndsPlaySessions: each way an auth session ends ends its
// play session at once (signed URLs 404), deletes its worker jobs, and
// emits exactly one playback.stopped, with concurrent traffic running
// (this test is meant for -race; a deadlock fails by timeout).
func TestX2EveryAuthEndEndsPlaySessions(t *testing.T) {
	for _, way := range x2EndWays() {
		t.Run(way.name, func(t *testing.T) {
			e := newEnv(t, envOpts{limits: noLimits()})
			e.makePlayable()
			_, alice, admin := e.personas()
			var mu sync.Mutex
			stopped := map[string]int{}
			e.pb.OnPlayback(func(ev playback.PlaybackEvent) {
				if ev.Type == playback.EventStopped {
					mu.Lock()
					stopped[ev.PlaySessionID]++
					mu.Unlock()
				}
			})
			ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
			jobs := jobIDsOf(t, e, ps.ID)
			if len(jobs) < 2 {
				t.Fatalf("jobs %v", jobs)
			}
			if r := e.do("GET", ps.URL, "", nil); r.status != 200 {
				t.Fatalf("master before: %d", r.status)
			}
			// Concurrent traffic that must neither deadlock nor 500.
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var fiveHundreds atomic.Int64
			var firstFail atomic.Value // the first 5xx, described
			for i := 0; i < 6; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						for i, r := range []result{
							e.do("GET", ps.URL, "", nil),
							e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 1000, "state": "playing"}),
							e.do("GET", "/api/v1/playback/sessions", alice.AccessToken, nil),
						} {
							if r.status >= 500 {
								fiveHundreds.Add(1)
								what := [...]string{"master playlist", "progress", "session list"}[i]
								firstFail.CompareAndSwap(nil, fmt.Sprintf("%s: %d %.300s", what, r.status, r.body))
							}
						}
					}
				}()
			}
			time.Sleep(50 * time.Millisecond)
			watchdog := time.AfterFunc(20*time.Second, func() { panic("ending the auth session deadlocked") })
			way.end(e, alice, admin)
			watchdog.Stop()
			close(stop)
			wg.Wait()
			if n := fiveHundreds.Load(); n != 0 {
				t.Errorf("%d responses were 5xx while the auth session ended; the first: %v", n, firstFail.Load())
			}
			if r := e.do("GET", ps.URL, "", nil); r.status != 404 {
				t.Errorf("signed URL after end: %d, want 404", r.status)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				got := map[string]bool{}
				for _, d := range e.pw.Counts().Deleted {
					got[d] = true
				}
				all := true
				for _, j := range jobs {
					all = all && got[j]
				}
				if all {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("worker jobs %v not all deleted: %v", jobs, e.pw.Counts().Deleted)
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(100 * time.Millisecond)
			if _, err := e.pb.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			n := stopped[ps.ID]
			mu.Unlock()
			if n != 1 {
				t.Errorf("%d playback.stopped events for the play session, want exactly 1", n)
			}
		})
	}
}

// TestX2OwnSessionEndedByNewSignInIsPlaySessionEnded: play_session_ended
// is answered for the caller's own play session that ended while its sign-in
// session still exists. A play session whose sign-in session ended (here:
// the same device signed in again, which replaces the old auth session) is
// removed with it, so even its owner gets a plain not_found. The positive
// cases on the API (stopped, replaced by a new play session on the device)
// are checked here too; idle and the 24 h cap are in the playback package.
func TestX2OwnSessionEndedByNewSignInIsPlaySessionEnded(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	again := e.signIn("sub-alice", "Alice", alice.Device.ID)
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+ps.ID, again.AccessToken, nil), 404, "not_found")
	e.problem(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", again.AccessToken, map[string]any{"position_ms": 1, "state": "playing"}), 404, "not_found")
	e.problem(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, again.AccessToken, nil), 404, "not_found")

	// Same sign-in session: a play session replaced by a new one on the
	// device, and a stopped one, are play_session_ended.
	replaced := e.startPlay(again.AccessToken, map[string]any{})
	current := e.startPlay(again.AccessToken, map[string]any{})
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+replaced.ID, again.AccessToken, nil), 404, "play_session_ended")
	if r := e.do("DELETE", "/api/v1/playback/sessions/"+current.ID, again.AccessToken, nil); r.status != 204 {
		t.Fatalf("stop: %d %s", r.status, r.body)
	}
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+current.ID, again.AccessToken, nil), 404, "play_session_ended")
}

// TestX2SessionEndHookErrorRollsBack: when a hook fails, ending the auth
// session is rolled back as a whole: the caller gets an error response (not
// success), the auth session and the play session are intact, and once the
// hook works again the same operation succeeds and ends both.
func TestX2SessionEndHookErrorRollsBack(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	var fail atomic.Bool
	e.auth.BeforeSessionsEnd(func(ctx context.Context, tx *sqlTx, ids []string) (func(), error) {
		if fail.Load() {
			return nil, errors.New("hook failed")
		}
		return nil, nil
	})
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	fail.Store(true)
	r := e.do("POST", "/api/v1/auth/sign-out", alice.AccessToken, nil)
	if r.status == 204 {
		t.Fatalf("sign-out reported success although the hook failed")
	}
	if r.status != http.StatusInternalServerError && r.status != http.StatusServiceUnavailable {
		t.Errorf("sign-out with a failing hook: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/api/v1/me", alice.AccessToken, nil); r.status != 200 {
		t.Errorf("auth session lost although sign-out failed: %d", r.status)
	}
	if r := e.do("GET", ps.URL, "", nil); r.status != 200 {
		t.Errorf("play session ended although the transaction rolled back: %d", r.status)
	}
	// Refresh-token reuse with a failing hook: no tokens, session not
	// silently kept as valid with the stolen token.
	r1 := e.do("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": alice.RefreshToken})
	if r1.status != 200 {
		t.Fatalf("refresh: %d", r1.status)
	}
	r2 := e.do("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": alice.RefreshToken})
	if r2.status == 200 {
		t.Fatalf("a reused refresh token was accepted while the hook failed")
	}
	fail.Store(false)
	r3 := e.do("POST", "/api/v1/auth/refresh", "", map[string]any{"refresh_token": alice.RefreshToken})
	if r3.status != 401 {
		t.Errorf("reuse after the hook recovered: %d, want 401 and revocation", r3.status)
	}
	if r := e.do("GET", ps.URL, "", nil); r.status != 404 {
		t.Errorf("play session survived the revocation: %d", r.status)
	}
}
