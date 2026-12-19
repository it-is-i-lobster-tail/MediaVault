package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func xJobIDs(v View) []string {
	var out []string
	for _, j := range v.Plan.Jobs {
		out = append(out, j)
	}
	return out
}

func xStopped(fx *fixture, id string) int {
	n := 0
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == id {
			n++
		}
	}
	return n
}

func xDeleted(fx *fixture) []string { fx.drain(); return fx.w.Counts().Deleted }

func xWantDeleted(t *testing.T, fx *fixture, label string, jobs []string) {
	t.Helper()
	if len(jobs) < 2 {
		t.Fatalf("%s: HLS session has %d jobs", label, len(jobs))
	}
	del := xDeleted(fx)
	for _, j := range jobs {
		if !slices.Contains(del, j) {
			t.Errorf("%s: worker job %s was not deleted (deleted: %v)", label, j, del)
		}
	}
}

// TestXJobsDeletedOnEveryEnd checks every way a play session can end deletes
// its worker jobs and announces the stop once.
func TestXJobsDeletedOnEveryEnd(t *testing.T) {
	ctx := context.Background()
	hls := func(fx *fixture, p auth.Principal) View {
		return fx.create(p, CreateRequest{MediaFileID: fx.hlsFileID})
	}
	type end func(fx *fixture, v View)
	cases := map[string]end{
		"explicit stop": func(fx *fixture, v View) {
			if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
				t.Fatal(err)
			}
		},
		"stop with position": func(fx *fixture, v View) {
			p := int64(1000)
			if err := fx.svc.Stop(ctx, fx.alice, v.ID, &p); err != nil {
				t.Fatal(err)
			}
		},
		"new session on the device": func(fx *fixture, v View) {
			fx.create(fx.alice, CreateRequest{})
		},
		"auth session revoked": func(fx *fixture, v View) {
			if err := fx.signOut(fx.alice.SessionID); err != nil {
				t.Fatal(err)
			}
		},
		"device revoked": func(fx *fixture, v View) {
			// auth.RevokeDevice: the hook, then the device row.
			if err := fx.signOut(fx.alice.SessionID); err != nil {
				t.Fatal(err)
			}
			if _, err := fx.f.DB.Exec(`DELETE FROM devices WHERE id = ?`, fx.alice.DeviceID); err != nil {
				t.Fatal(err)
			}
		},
		"idle sweep": func(fx *fixture, v View) {
			fx.clock.Add(IdleTimeout + time.Second)
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"hard cap sweep": func(fx *fixture, v View) {
			for range 80 {
				fx.clock.Add(20 * time.Minute)
				_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused})
				if fx.clock.Now().After(time.UnixMilli(v.CreatedAt).Add(MaxSessionAge + time.Minute)) {
					break
				}
			}
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"media file deleted": func(fx *fixture, v View) {
			if _, err := fx.f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, fx.hlsFileID); err != nil {
				t.Fatal(err)
			}
			fx.clock.Add(time.Second)
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"item deleted": func(fx *fixture, v View) {
			if _, err := fx.f.DB.Exec(`DELETE FROM items WHERE id = ?`, fx.f.MatrixID); err != nil {
				t.Fatal(err)
			}
			fx.clock.Add(time.Second)
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"user deleted": func(fx *fixture, v View) {
			// auth.DeleteUser: the hook for every session, then the user.
			for _, p := range []string{fx.alice.SessionID, fx.alice2.SessionID} {
				if err := fx.signOut(p); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := fx.f.DB.Exec(`DELETE FROM users WHERE id = ?`, fx.f.AliceID); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, do := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			v := hls(fx, fx.alice)
			jobs := xJobIDs(v)
			if _, err := fx.svc.Init(ctx, mustResolve(t, fx, v), "v"); err != nil { // job exists on the worker
				t.Fatal(err)
			}
			do(fx, v)
			xWantDeleted(t, fx, name, jobs)
			if n := xStopped(fx, v.ID); n != 1 {
				t.Errorf("%s: %d playback.stopped events, want 1", name, n)
			}
			// Nothing of a second, unrelated session was touched.
		})
	}
}

func mustResolve(t *testing.T, fx *fixture, v View) Session {
	t.Helper()
	psid, tok := tokenOf(t, v.URL)
	s, err := fx.svc.ResolveSigned(context.Background(), psid, tok)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return s
}

// TestXEndingLeavesOthersAlone: ending one session deletes only its jobs.
func TestXEndingLeavesOthersAlone(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	a := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	b := fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID})
	if err := fx.svc.Stop(ctx, fx.alice, a.ID, nil); err != nil {
		t.Fatal(err)
	}
	for _, j := range xJobIDs(b) {
		if slices.Contains(xDeleted(fx), j) {
			t.Fatalf("job %s of the other session deleted", j)
		}
	}
	// An end of alice's auth session leaves alice2's session alone.
	if err := fx.signOut(fx.alice.SessionID); err != nil {
		t.Fatal(err)
	}
	if g, err := fx.svc.Get(ctx, fx.alice2, b.ID); err != nil || g.EndedAt != nil {
		t.Fatalf("other session: %v %v", g.EndedAt, err)
	}
}

// loopWorker always claims the job does not exist.
type loopWorker struct {
	Worker
	mu                   sync.Mutex
	creates, inits, segs int
}

func (l *loopWorker) HLSCreate(ctx context.Context, id string, req worker.HLSJobRequest) (*worker.HLSJobInfo, error) {
	l.mu.Lock()
	l.creates++
	l.mu.Unlock()
	return l.Worker.HLSCreate(ctx, id, req)
}

func (l *loopWorker) HLSInit(context.Context, string) ([]byte, error) {
	l.mu.Lock()
	l.inits++
	l.mu.Unlock()
	return nil, &worker.Error{Status: http.StatusNotFound, Code: worker.CodeJobNotFound, Message: "no such job"}
}

func (l *loopWorker) HLSSegment(context.Context, string, int) (io.ReadCloser, int64, error) {
	l.mu.Lock()
	l.segs++
	l.mu.Unlock()
	return nil, 0, &worker.Error{Status: http.StatusNotFound, Code: worker.CodeJobNotFound, Message: "no such job"}
}

// TestXJobNotFoundRecreatesOnceThenGivesUp: a worker that keeps saying
// job_not_found gets one create and one retry, never a loop, and the answer
// is retryable rather than a 404 about the client's URL.
func TestXJobNotFoundRecreatesOnceThenGivesUp(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	lw := &loopWorker{Worker: fx.w}
	svc, err := New(Deps{Access: fx.f.Access, DB: fx.f.DB, Library: fx.f.Store, Worker: lw, Signer: fx.svc.signer,
		Roots: map[string]string{"films": fx.films, "tv": fx.tv}, DataDir: fx.dataDir, Now: fx.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Create(ctx, fx.alice, CreateRequest{MediaFileID: fx.hlsFileID, ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()})
	if err != nil {
		t.Fatal(err)
	}
	psid, tok := tokenOf(t, v.URL)
	sess, err := svc.ResolveSigned(ctx, psid, tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Init(ctx, sess, "v"); err == nil {
		t.Fatal("init succeeded against a worker that has no job")
	} else if errors.Is(err, ErrNotFound) {
		t.Fatalf("a job the worker keeps losing is reported as a missing resource: %v", err)
	}
	if lw.creates != 1 || lw.inits != 2 {
		t.Fatalf("creates=%d inits=%d, want 1 and 2", lw.creates, lw.inits)
	}
	if _, _, err := svc.Segment(ctx, sess, "v", 3); err == nil {
		t.Fatal("segment succeeded")
	}
	if lw.creates != 2 || lw.segs != 2 {
		t.Fatalf("creates=%d segs=%d, want 2 and 2", lw.creates, lw.segs)
	}
}

// TestXRecreateUsesTheCurrentFile: when the worker lost the job and the file
// was replaced meanwhile, the re-created job carries the new file's cut
// points, not the stale ones.
func TestXRecreateUsesTheCurrentFile(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	sess := mustResolve(t, fx, v)
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	fx.w.Forget()
	fx.w.KeyframeStepMs = 10_000
	p := filepath.Join(fx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
	if err := os.WriteFile(p, []byte("a different, longer file than before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	job, ok := fx.w.Job(sess.Plan.Jobs["v"])
	if !ok {
		t.Fatal("no job")
	}
	if len(job.SegmentStartsMS) != 60 {
		t.Fatalf("re-created job has %d segments, want 60 for the replaced file (10 s keyframes)", len(job.SegmentStartsMS))
	}
}

// TestXConcurrentCreateOnOneDevice: many Creates on one device at once leave
// exactly one active session and never fail.
func TestXConcurrentCreateOnOneDevice(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	ids := make(chan string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := CreateRequest{ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()}
			if i%2 == 0 {
				req.MediaFileID = fx.hlsFileID
			}
			v, err := fx.svc.Create(ctx, fx.alice, req)
			if err != nil {
				errs <- err
				return
			}
			ids <- v.ID
		}()
	}
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		t.Errorf("create: %v", err)
	}
	var active int
	if err := fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE device_id = ? AND ended_at IS NULL`, fx.alice.DeviceID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("%d active play sessions on one device", active)
	}
	var total int
	_ = fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE device_id = ?`, fx.alice.DeviceID).Scan(&total)
	if total != len(ids) {
		t.Errorf("%d rows for %d successful creates", total, len(ids))
	}
	// Every ended session announced its stop exactly once, and the
	// survivor not at all.
	stops := map[string]int{}
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped {
			stops[e.PlaySessionID]++
		}
	}
	for id, c := range stops {
		if c != 1 {
			t.Errorf("session %s stopped %d times", id, c)
		}
	}
	if len(stops) != total-1 {
		t.Errorf("%d stopped events for %d ended sessions", len(stops), total-1)
	}
}

// TestXConcurrentProgressStopSweep stresses progress, stop, sweep and
// auth-session ends together (run under -race).
func TestXConcurrentProgressStopSweep(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	for round := range 20 {
		v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch i {
				case 0:
					_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 590_000, State: StatePaused})
				case 1:
					p := int64(595_000)
					_ = fx.svc.Stop(ctx, fx.alice, v.ID, &p)
				case 2:
					_, _ = fx.svc.Sweep(ctx)
				case 3:
					_ = fx.signOut("no-such-auth-session")
				}
			}()
		}
		wg.Wait()
		if n := xStopped(fx, v.ID); n > 1 {
			t.Fatalf("round %d: session announced stopped %d times", round, n)
		}
		if _, count, _, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID); count > int64(round+1) {
			t.Fatalf("round %d: play_count %d, more than one per play session", round, count)
		}
		// Make the next round's end-zone report count again.
		fx.clock.Add(time.Minute)
	}
}

// TestXProgressBoundaries pins the start/end zone thresholds at their exact
// edges, through the service.
func TestXProgressBoundaries(t *testing.T) {
	type c struct {
		name    string
		dur     int64
		pos     int64
		played  int64
		savedAt int64 // position stored (after a prior resume position of 100 s when prior is set)
		prior   bool
	}
	cases := []c{
		// 10 minute item: 90% = 540 000. Not "longer than 10 minutes", so no tail rule.
		{"10min: 89.999%", 600_000, 539_999, 0, 539_999, false},
		{"10min: exactly 90%", 600_000, 540_000, 1, 0, false},
		{"10min: 1 ms short of the end", 600_000, 599_999, 1, 0, false},
		// start zone: below 30 s or below 5%
		{"10min: 29 999 ms", 600_000, 29_999, 0, 0, false},
		{"10min: exactly 30 s (= exactly 5%)", 600_000, 30_000, 0, 30_000, false},
		{"10min: 29 999 ms with a prior position moves it", 600_000, 29_999, 0, 29_999, true},
		// 1 hour: 5% = 180 000
		{"1h: 179 999 (just under 5%)", 3_600_000, 179_999, 0, 0, false},
		{"1h: exactly 5%", 3_600_000, 180_000, 0, 180_000, false},
		// 1 hour: 90% = 3 240 000, within-60 s of the end = 3 540 000
		{"1h: 3 239 999", 3_600_000, 3_239_999, 0, 3_239_999, false},
		{"1h: 3 240 000", 3_600_000, 3_240_000, 1, 0, false},
		// short item: 20 s; 5% = 1 s, but under 30 s it is the start zone; 90% = 18 s ends first
		{"20s: 17 999", 20_000, 17_999, 0, 0, false},
		{"20s: 18 000", 20_000, 18_000, 1, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			ctx := context.Background()
			// Make the file's duration what the case needs.
			editJSON(t, fx.f.DB, "media_files", "probe", fx.directID, func(m map[string]any) { m["duration_ms"] = tc.dur })
			if _, err := fx.f.DB.Exec(`UPDATE media_files SET duration_ms = ? WHERE id = ?`, tc.dur, fx.directID); err != nil {
				t.Fatal(err)
			}
			if tc.prior {
				v := fx.create(fx.alice, CreateRequest{})
				_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: min(100_000, tc.dur-1), State: StatePlaying})
				fx.clock.Add(10 * time.Second)
				if _, _, pos, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID); pos == 0 {
					t.Fatalf("prior position not stored")
				}
			}
			v := fx.create(fx.alice, CreateRequest{})
			if v.DurationMs != tc.dur {
				t.Fatalf("duration %d, want %d", v.DurationMs, tc.dur)
			}
			if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: tc.pos, State: StatePaused}); err != nil {
				t.Fatal(err)
			}
			played, count, pos, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID)
			if played != tc.played || pos != tc.savedAt || count != tc.played {
				t.Fatalf("played=%d count=%d pos=%d, want played=%d pos=%d", played, count, pos, tc.played, tc.savedAt)
			}
		})
	}
}

// editJSON rewrites the JSON object in row id's column col through f, in
// Go, so the test needs neither database's JSON functions. table and col
// are the callers' constants.
func editJSON(t *testing.T, d *sql.DB, table, col, id string, f func(map[string]any)) {
	t.Helper()
	var raw string
	if err := d.QueryRow(`SELECT `+col+` FROM `+table+` WHERE id = ?`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber() // numbers come back as written
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	f(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE `+table+` SET `+col+` = ? WHERE id = ?`, string(b), id); err != nil {
		t.Fatal(err)
	}
}

// TestXProgressUnknownDuration: with no known duration (probe 0, no
// runtime) nothing is ever "finished" and positions are still bounded: a
// position above 48 hours is refused (invalid input, a 400) and changes
// nothing; one below is stored as given.
func TestXProgressUnknownDuration(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	editJSON(t, fx.f.DB, "media_files", "probe", fx.directID, func(m map[string]any) { m["duration_ms"] = 0 })
	if _, err := fx.f.DB.Exec(`UPDATE media_files SET duration_ms = NULL WHERE id = ?`, fx.directID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.f.DB.Exec(`UPDATE items SET runtime_ms = NULL WHERE id = ?`, fx.f.MatrixID); err != nil {
		t.Fatal(err)
	}
	v := fx.create(fx.alice, CreateRequest{})
	// A position of 2^60 ms (36 million years) must not be stored as a
	// resume point: the client would be sent there on the next play.
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 1 << 60, State: StatePlaying}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an absurd position for an item of unknown length: %v, want invalid input", err)
	}
	played, count, pos, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID)
	if played != 0 || count != 0 || pos != 0 {
		t.Errorf("a refused position changed user data (played=%d count=%d pos=%d)", played, count, pos)
	}
	// Under 48 hours: stored as given, never finished by percentage.
	const long = 47 * 3600 * 1000
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: long, State: StatePaused}); err != nil {
		t.Fatal(err)
	}
	played, count, pos, _ = fx.userData(fx.f.AliceID, fx.f.MatrixID)
	if played != 0 || count != 0 || pos != long {
		t.Errorf("played=%d count=%d pos=%d, want 0 0 %d", played, count, pos, long)
	}
	// Same for the manual route.
	if _, err := fx.svc.SetItemProgress(ctx, fx.alice, fx.f.MatrixID, 1<<62); !errors.Is(err, ErrInvalid) {
		t.Errorf("manual progress of an absurd position: %v, want invalid input", err)
	}
	if _, _, pos, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID); pos != long {
		t.Errorf("a refused manual progress changed the position to %d", pos)
	}
}

// TestXProgressAfterStop and the state values.
func TestXProgressAfterStop(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	fx.clock.Add(time.Minute)
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 300_000, State: StatePlaying}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("progress after stop: %v", err)
	}
	if _, _, pos, ok := fx.userData(fx.f.AliceID, fx.f.MatrixID); ok && pos != 0 {
		t.Fatalf("progress after stop wrote position %d", pos)
	}
	// Stop again, with a position: says it ended and writes nothing.
	p := int64(400_000)
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, &p); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("second stop: %v", err)
	}
	if _, _, pos, ok := fx.userData(fx.f.AliceID, fx.f.MatrixID); ok && pos != 0 {
		t.Fatalf("stop of an ended session wrote position %d", pos)
	}
	for _, st := range []string{"", "stopped", "PLAYING", "buffering", " playing"} {
		v2 := fx.create(fx.alice, CreateRequest{})
		if err := fx.svc.Progress(ctx, fx.alice, v2.ID, ProgressReport{PositionMs: 1, State: st}); !errors.Is(err, ErrInvalid) {
			t.Errorf("state %q: %v", st, err)
		}
	}
}

// TestXOtherUsersSessions: every operation on another user's play session
// is the same ErrNotFound as on a session that never existed, and changes
// nothing.
func TestXOtherUsersSessions(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	gone := db.NewID()
	for _, who := range []auth.Principal{fx.bob, fx.admin} {
		ge, _ := func() (error, error) { _, err := fx.svc.Get(ctx, who, v.ID); return err, nil }()
		pe := fx.svc.Progress(ctx, who, v.ID, ProgressReport{PositionMs: 300_000, State: StatePlaying})
		pos := int64(300_000)
		se := fx.svc.Stop(ctx, who, v.ID, &pos)
		for op, err := range map[string]error{"get": ge, "progress": pe, "stop": se} {
			if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
				t.Errorf("%s by another user: %v", op, err)
			}
		}
		_, ge2 := fx.svc.Get(ctx, who, gone)
		pe2 := fx.svc.Progress(ctx, who, gone, ProgressReport{PositionMs: 300_000, State: StatePlaying})
		if ge.Error() != ge2.Error() || pe.Error() != pe2.Error() {
			t.Errorf("another user's session differs from a missing one: %q vs %q, %q vs %q", ge, ge2, pe, pe2)
		}
	}
	if g, err := fx.svc.Get(ctx, fx.alice, v.ID); err != nil || g.EndedAt != nil || g.PositionMs != 0 {
		t.Fatalf("session changed by another user: %+v %v", g.Session, err)
	}
}

// TestXAccessLostMidSession: a user who loses the library mid-session gets
// 404 everywhere that reads, still can stop, and signed URLs die.
func TestXAccessLostMidSession(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	if err := fx.f.Access.Revoke(ctx, access.Actor{UserID: fx.f.AdminID}, fx.f.FilmsShare.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.f.DB.Exec(`DELETE FROM user_library_access WHERE user_id = ?`, fx.f.AliceID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("signed url still resolves: %v", err)
	}
	if _, err := fx.svc.Get(ctx, fx.alice, v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 300_000, State: StatePlaying}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("progress: %v", err)
	}
	if _, _, pos, ok := fx.userData(fx.f.AliceID, fx.f.MatrixID); ok && pos != 0 {
		t.Fatalf("progress written without access: %d", pos)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("create: %v", err)
	}
	// Stopping one's own session needs no library access, and ends it.
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	var ended any
	_ = fx.f.DB.QueryRow(`SELECT ended_at FROM play_sessions WHERE id = ?`, v.ID).Scan(&ended)
	if ended == nil {
		t.Fatal("session not ended")
	}
}

// TestXResolveSignedBoundaries: idle and age limits at their edges, and a
// failed resolve does not count as activity.
func TestXResolveSignedBoundaries(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)

	// Failed resolves do not keep a session alive.
	fx.clock.Add(IdleTimeout - 30*time.Second)
	bad := tok[:len(tok)-1] + "A"
	if bad == tok {
		bad = tok[:len(tok)-1] + "B"
	}
	for range 3 {
		if _, err := fx.svc.ResolveSigned(ctx, psid, bad); err == nil {
			t.Fatal("tampered token resolved")
		}
	}
	fx.clock.Add(time.Minute)
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("idle session kept alive by failed requests: %v", err)
	}

	// Exactly 30 minutes idle is still alive; one millisecond more is not.
	fx2 := newFixture(t)
	v2 := fx2.create(fx2.alice, CreateRequest{})
	p2, t2 := tokenOf(t, v2.URL)
	fx2.clock.Add(IdleTimeout)
	if _, err := fx2.svc.ResolveSigned(ctx, p2, t2); err != nil {
		t.Fatalf("session idle for exactly the timeout: %v", err)
	}
	fx3 := newFixture(t)
	v3 := fx3.create(fx3.alice, CreateRequest{})
	p3, t3 := tokenOf(t, v3.URL)
	fx3.clock.Add(IdleTimeout + time.Millisecond)
	if _, err := fx3.svc.ResolveSigned(ctx, p3, t3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session idle for the timeout plus 1 ms: %v", err)
	}
}

// TestXURLsAtTheCap: URLs signed at creation work to the 24 h cap and not
// past it, even for a session kept alive.
func TestXURLsAtTheCap(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	created := time.UnixMilli(v.CreatedAt)
	if v.ExpiresAt > created.Add(MaxSessionAge).UnixMilli() {
		t.Fatalf("expires_at %v is past the 24 h cap %v", time.UnixMilli(v.ExpiresAt), created.Add(MaxSessionAge))
	}
	psid, tok := tokenOf(t, v.URL)
	for fx.clock.Now().Before(created.Add(MaxSessionAge - time.Hour)) {
		fx.clock.Add(20 * time.Minute)
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
		t.Fatalf("URL an hour before the cap: %v", err)
	}
	for fx.clock.Now().Before(created.Add(MaxSessionAge + time.Second)) {
		fx.clock.Add(10 * time.Minute)
		_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused})
	}
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session older than the cap resolves: %v", err)
	}
	if _, err := fx.svc.Get(ctx, fx.alice, v.ID); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("get past the cap: %v", err)
	}
}

// TestXMediaFileChanges: the file replaced, removed or turned into
// something else after the session was created.
func TestXMediaFileChanges(t *testing.T) {
	ctx := context.Background()
	rel := "The Matrix (1999)/The Matrix (1999).mkv"
	open := func(fx *fixture) (*DirectFile, error) {
		v := fx.create(fx.alice, CreateRequest{})
		return fx.svc.OpenDirect(ctx, mustResolve(t, fx, v))
	}
	t.Run("removed", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{})
		sess := mustResolve(t, fx, v)
		os.Remove(filepath.Join(fx.films, rel))
		if _, err := fx.svc.OpenDirect(ctx, sess); !errors.Is(err, ErrNotFound) {
			t.Fatalf("removed file: %v", err)
		}
	})
	t.Run("replaced by a directory", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{})
		sess := mustResolve(t, fx, v)
		p := filepath.Join(fx.films, rel)
		os.Remove(p)
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if f, err := fx.svc.OpenDirect(ctx, sess); err == nil {
			f.Close()
			t.Fatal("a directory was opened for direct play")
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatalf("directory: %v", err)
		}
	})
	t.Run("replaced by a symlink out of the root", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{})
		sess := mustResolve(t, fx, v)
		secret := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(secret, []byte("top secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(fx.films, rel)
		os.Remove(p)
		if err := os.Symlink(secret, p); err != nil {
			t.Skip(err)
		}
		if f, err := fx.svc.OpenDirect(ctx, sess); err == nil {
			b, _ := io.ReadAll(f)
			f.Close()
			t.Fatalf("symlink out of the root served %q", b)
		}
		// Through the other entry points too.
		if _, _, err := fx.svc.statMedia(libraryLocation(t, fx)); err == nil {
			t.Fatal("statMedia followed a symlink out of the root")
		}
	})
	t.Run("directory symlinked out of the root", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{})
		sess := mustResolve(t, fx, v)
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "The Matrix (1999).mkv"), []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(fx.films, "The Matrix (1999)")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(fx.films, "The Matrix (1999)")); err != nil {
			t.Skip(err)
		}
		if f, err := fx.svc.OpenDirect(ctx, sess); err == nil {
			f.Close()
			t.Fatal("a directory symlinked out of the root was followed")
		}
	})
	t.Run("replaced by a fifo", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{})
		sess := mustResolve(t, fx, v)
		p := filepath.Join(fx.films, rel)
		os.Remove(p)
		if err := mkfifo(p); err != nil {
			t.Skip(err)
		}
		done := make(chan error, 1)
		go func() {
			f, err := fx.svc.OpenDirect(ctx, sess)
			if f != nil {
				f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a fifo was opened for direct play")
			}
		case <-time.After(3 * time.Second):
			// Unblock the stuck open so the goroutine ends, then fail.
			if w, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
				w.Close()
			}
			<-done
			t.Fatal("opening a fifo in place of the media file blocks the request forever")
		}
	})
	t.Run("replaced in place: HLS cut points follow the file", func(t *testing.T) {
		fx := newFixture(t)
		v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
		sess := mustResolve(t, fx, v)
		if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
			t.Fatal(err)
		}
		calls := fx.w.Counts().Keyframes
		if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
			t.Fatal(err)
		}
		if fx.w.Counts().Keyframes != calls {
			t.Fatal("keyframes fetched again for an unchanged file")
		}
		p := filepath.Join(fx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
		if err := os.WriteFile(p, []byte("replaced with other content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
			t.Fatal(err)
		}
		if fx.w.Counts().Keyframes != calls+1 {
			t.Fatal("keyframes not fetched again after the file changed")
		}
	})
	t.Run("unchanged file serves", func(t *testing.T) {
		fx := newFixture(t)
		f, err := open(fx)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	})
}

// TestXSubtitleUnreadableExternal: an external subtitle that vanished or was
// swapped for a symlink out of the root is a 404, not served.
func TestXSubtitleExternalEscapes(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	sess := mustResolve(t, fx, v)
	var ext SubtitleTrack
	for _, s := range v.SubtitleTracks {
		if s.External {
			ext = s
		}
	}
	if ext.Key == "" {
		t.Skip("fixture has no external subtitle")
	}
	secret := filepath.Join(t.TempDir(), "secret.srt")
	if err := os.WriteFile(secret, []byte("1\n00:00:01,000 --> 00:00:02,000\nsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(fx.films, "The Matrix (1999)", "The Matrix (1999).en.srt")
	os.Remove(p)
	if err := os.Symlink(secret, p); err != nil {
		t.Skip(err)
	}
	// A cached conversion of the genuine file may answer; a fresh worker
	// call for a path outside the root must not happen.
	before := fx.w.Counts().Subtitle
	if b, err := fx.svc.SubtitleVTT(ctx, sess, ext.Key); err == nil && fx.w.Counts().Subtitle > before {
		t.Fatalf("a symlink out of the media root was handed to the worker (%q)", b)
	}
}

func libraryLocation(t *testing.T, fx *fixture) library.FileLocation {
	t.Helper()
	loc, err := fx.f.Store.GetMediaFile(context.Background(), access.System, fx.directID)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// gateWorker holds HLSInit until released, so a test can end the play
// session while a media request is in flight.
type gateWorker struct {
	Worker
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gateWorker) HLSInit(ctx context.Context, id string) ([]byte, error) {
	g.once.Do(func() {
		g.entered <- struct{}{}
		<-g.release
	})
	return g.Worker.HLSInit(ctx, id)
}

// TestXNoJobAfterTheSessionEnded: a media request that was resolved just
// before the play session ended must not leave a worker job (and its
// ffmpeg) behind by re-creating the job the end just deleted.
func TestXNoJobAfterTheSessionEnded(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	gw := &gateWorker{Worker: fx.w, entered: make(chan struct{}), release: make(chan struct{})}
	svc, err := New(Deps{Access: fx.f.Access, DB: fx.f.DB, Library: fx.f.Store, Worker: gw, Signer: fx.svc.signer,
		Roots: map[string]string{"films": fx.films, "tv": fx.tv}, DataDir: fx.dataDir, Now: fx.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Create(ctx, fx.alice, CreateRequest{MediaFileID: fx.hlsFileID, ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()})
	if err != nil {
		t.Fatal(err)
	}
	psid, tok := tokenOf(t, v.URL)
	sess, err := svc.ResolveSigned(ctx, psid, tok)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := svc.Init(ctx, sess, "v"); done <- err }()
	<-gw.entered
	if err := svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	close(gw.release)
	<-done
	svc.bgWG.Wait() // the stop's job deletions
	for r, j := range v.Plan.Jobs {
		if _, ok := fx.w.Job(j); ok {
			t.Errorf("worker job of rendition %s exists after the play session ended: the in-flight request re-created it", r)
		}
	}
}
