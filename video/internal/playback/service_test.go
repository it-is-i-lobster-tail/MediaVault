package playback

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func TestCreateDirectAndHLS(t *testing.T) {
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	if v.Mode != ModeDirect || v.MediaFileID != fx.directID {
		t.Fatalf("mode %s file %s, want direct on %s", v.Mode, v.MediaFileID, fx.directID)
	}
	if !strings.HasPrefix(v.URL, PathPrefix+v.ID+"/") || !strings.HasSuffix(v.URL, "/file") {
		t.Fatalf("url %q", v.URL)
	}
	if v.ExpiresAt != fx.clock.Now().Add(MaxSessionAge).Truncate(time.Second).UnixMilli() {
		t.Fatalf("expires_at %d, want created_at + 24 h", v.ExpiresAt)
	}
	if v.State != StatePlaying || v.DeviceID != fx.alice.DeviceID || v.CreatedAt != fx.clock.Now().UnixMilli() || v.EndedAt != nil {
		t.Fatalf("state %s device %s created %d ended %v", v.State, v.DeviceID, v.CreatedAt, v.EndedAt)
	}
	if v.Video.Delivery != DeliveryCopy || v.Video.BitRate != 5_000_000 || v.Video.BitDepth != 8 || v.Video.Profile != "High" {
		t.Fatalf("video %+v", v.Video)
	}
	if v.Plan.Part != (PartPlan{Index: 0, Count: 1, ItemDurationMs: 600_000}) {
		t.Fatalf("part %+v", v.Plan.Part)
	}
	if len(v.SubtitleTracks) != 2 || !v.SubtitleTracks[0].Deliverable || v.SubtitleTracks[0].URL == "" {
		t.Fatalf("subtitle tracks %+v", v.SubtitleTracks)
	}
	if fx.w.Counts().Keyframes != 0 {
		t.Fatal("direct play asked the worker for keyframes")
	}

	h := fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID})
	if h.Mode != ModeHLS || !strings.HasSuffix(h.URL, "/hls/master.m3u8") {
		t.Fatalf("hls session %+v", h)
	}
	if len(h.Session.Plan.Jobs) != 3 { // video + two audio renditions
		t.Fatalf("jobs %v", h.Session.Plan.Jobs)
	}
	seen := map[string]bool{}
	for _, j := range h.Session.Plan.Jobs {
		if !db.ValidID(j) || seen[j] {
			t.Fatalf("job ids not distinct UUIDs: %v", h.Session.Plan.Jobs)
		}
		seen[j] = true
	}
	// Audio as delivered: ac3 copied, dts converted to eac3.
	got := map[int]string{}
	for _, a := range h.AudioTracks {
		got[a.Stream] = a.Delivery + ":" + a.Codec
		if a.Name == "" || a.BitRate <= 0 {
			t.Fatalf("audio track without name or bit rate: %+v", a)
		}
	}
	if got[1] != "copy:ac3" || got[2] != "eac3:eac3" {
		t.Fatalf("audio deliveries %v", got)
	}
	var pgs SubtitleTrack
	for _, s := range h.SubtitleTracks {
		if s.Format == "pgs" {
			pgs = s
		}
		if s.Name == "" {
			t.Fatalf("subtitle track without name: %+v", s)
		}
	}
	if pgs.Deliverable || pgs.URL != "" {
		t.Fatalf("bitmap subtitle offered for delivery: %+v", pgs)
	}
	if fx.w.Counts().Keyframes != 1 {
		t.Fatalf("keyframe calls %d, want 1", fx.w.Counts().Keyframes)
	}
	if evs := fx.playEvents(); len(evs) != 2 || evs[0].Type != EventStarted {
		t.Fatalf("events %+v", evs)
	}
}

func TestCreateAccess(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	caps := appleTVCaps()
	cases := []struct {
		name string
		p    auth.Principal
		req  CreateRequest
		want error
	}{
		{"user without access", fx.bob, CreateRequest{ItemID: fx.f.MatrixID}, ErrNotFound},
		{"unknown item", fx.alice, CreateRequest{ItemID: "00000000-0000-4000-8000-000000000000"}, ErrNotFound},
		{"hidden library", fx.alice, CreateRequest{ItemID: fx.f.VideoIDs[0]}, ErrNotFound},
		{"file of another item", fx.alice, CreateRequest{ItemID: fx.f.AlienID, MediaFileID: fx.directID}, ErrNotFound},
		{"container", fx.alice, CreateRequest{ItemID: fx.f.SeriesID}, ErrInvalid},
		{"not probed for video", fx.alice, CreateRequest{ItemID: fx.f.AlienID}, ErrUnsupported},
		{"forced direct impossible", fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Prefer: PreferDirect}, ErrUnsupported},
		{"no device", auth.Principal{UserID: fx.f.AliceID}, CreateRequest{ItemID: fx.f.MatrixID}, ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.req.Capabilities = caps
			_, err := fx.svc.Create(ctx, c.p, c.req)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	// The admin browses under the same rule (all libraries here).
	fx.create(fx.admin, CreateRequest{})
	var n int
	_ = fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE user_id = ?`, fx.f.BobID).Scan(&n)
	if n != 0 {
		t.Fatalf("%d play sessions written for a refused caller", n)
	}
}

func TestOnePlaySessionPerDevice(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	first := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	firstJobs := jobIDs(first.Session.Plan)
	psid, tok := tokenOf(t, first.URL)
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
		t.Fatal(err)
	}
	other := fx.create(fx.alice2, CreateRequest{}) // another device is untouched
	second := fx.create(fx.alice, CreateRequest{})

	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first session's URL still resolves: %v", err)
	}
	if _, err := fx.svc.Get(ctx, fx.alice, first.ID); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("first session after replacement: %v, want ErrSessionEnded", err)
	}
	if r := fx.row(first.ID); r.EndedAt == nil || r.State != StateEnded {
		t.Fatalf("replaced session row: state %s ended %v", r.State, r.EndedAt)
	}
	fx.drain()
	deleted := fx.w.Counts().Deleted
	for _, j := range firstJobs {
		if !contains(deleted, j) {
			t.Errorf("worker job %s of the replaced session was not deleted (deleted %v)", j, deleted)
		}
	}
	var active int
	_ = fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE device_id = ? AND ended_at IS NULL`, fx.alice.DeviceID).Scan(&active)
	if active != 1 {
		t.Fatalf("%d active play sessions on one device", active)
	}
	if _, err := fx.svc.Get(ctx, fx.alice2, other.ID); err != nil {
		t.Fatal(err)
	}
	stopped := 0
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == first.ID {
			stopped++
			if e.State != StateEnded {
				t.Errorf("replaced session's stopped event has state %s, want ended", e.State)
			}
		}
	}
	if stopped != 1 {
		t.Fatalf("%d stopped events for the replaced session", stopped)
	}
	_ = second

	// Concurrent creates on one device leave exactly one active session.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()})
		}()
	}
	wg.Wait()
	_ = fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE device_id = ? AND ended_at IS NULL`, fx.alice.DeviceID).Scan(&active)
	if active != 1 {
		t.Fatalf("%d active play sessions after concurrent creates", active)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// TestGetSignsOnce: the URLs are signed once, at creation, for the
// session's whole life; get returns the same ones and an ended session is
// told apart from another user's.
func TestGetSignsOnce(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{})
	fx.clock.Add(10 * time.Minute)
	g, err := fx.svc.Get(ctx, fx.alice, v.ID)
	if err != nil || g.URL != v.URL || g.ExpiresAt != v.ExpiresAt {
		t.Fatalf("get returned other URLs than were issued: %q %d vs %q %d (%v)", g.URL, g.ExpiresAt, v.URL, v.ExpiresAt, err)
	}
	if want := time.UnixMilli(v.CreatedAt).Add(MaxSessionAge).Truncate(time.Second).UnixMilli(); v.ExpiresAt != want {
		t.Fatalf("expires_at %d, want %d", v.ExpiresAt, want)
	}
	// Another user (even an admin) sees nothing: a plain not-found.
	for _, p := range []auth.Principal{fx.bob, fx.admin} {
		_, gerr := fx.svc.Get(ctx, p, v.ID)
		for name, err := range map[string]error{
			"get":      gerr,
			"stop":     fx.svc.Stop(ctx, p, v.ID, nil),
			"progress": fx.svc.Progress(ctx, p, v.ID, ProgressReport{PositionMs: 1, State: StatePaused}),
		} {
			if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
				t.Errorf("%s by another user: %v, want a plain not-found", name, err)
			}
		}
	}
	// The URL works until the 24 hour cap while the session is kept alive.
	psid, tok := tokenOf(t, v.URL)
	for fx.clock.Now().Before(time.UnixMilli(v.CreatedAt).Add(MaxSessionAge - time.Hour)) {
		fx.clock.Add(20 * time.Minute)
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused}); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatalf("URL stopped working after %s: %v", fx.clock.Now().Sub(time.UnixMilli(v.CreatedAt)), err)
		}
	}
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	// The owner's ended session is told apart, and has no URLs left.
	if _, err := fx.svc.Get(ctx, fx.alice, v.ID); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("get of an ended session: %v", err)
	}
	if r := fx.row(v.ID); r.State != StateStopped || r.EndedAt == nil {
		t.Fatalf("stopped row: state %s ended %v", r.State, r.EndedAt)
	}
	if e := fx.svc.view(fx.row(v.ID), library.ItemDetail{}); e.URL != "" || e.ExpiresAt != 0 || e.SubtitleTracks[0].URL != "" {
		t.Fatalf("an ended session's view carries URLs: %q %d", e.URL, e.ExpiresAt)
	}
}

// TestListPlaySessions: the caller's live sessions across devices, newest
// first, paged; ended ones and other users' are not listed.
func TestListPlaySessions(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	a1 := fx.create(fx.alice, CreateRequest{})
	fx.clock.Add(time.Second)
	a2 := fx.create(fx.alice2, CreateRequest{})
	fx.clock.Add(time.Second)
	fx.create(fx.admin, CreateRequest{})
	pg, err := fx.svc.List(ctx, fx.alice, "", 1)
	if err != nil || len(pg.Sessions) != 1 || pg.Sessions[0].ID != a2.ID || pg.NextCursor == "" {
		t.Fatalf("first page %+v %v", pg, err)
	}
	pg, err = fx.svc.List(ctx, fx.alice, pg.NextCursor, 1)
	if err != nil || len(pg.Sessions) != 1 || pg.Sessions[0].ID != a1.ID || pg.NextCursor != "" {
		t.Fatalf("second page %+v %v", pg, err)
	}
	if err := fx.svc.Stop(ctx, fx.alice, a1.ID, nil); err != nil {
		t.Fatal(err)
	}
	pg, err = fx.svc.List(ctx, fx.alice, "", 0)
	if err != nil || len(pg.Sessions) != 1 || pg.Sessions[0].ID != a2.ID {
		t.Fatalf("after stop %+v %v", pg, err)
	}
	// Idle sessions are not live, even before the sweep ends them.
	fx.clock.Add(IdleTimeout + time.Minute)
	if pg, _ := fx.svc.List(ctx, fx.alice, "", 0); len(pg.Sessions) != 0 {
		t.Fatalf("idle sessions listed: %d", len(pg.Sessions))
	}
	for _, bad := range []string{"x", "e30", "eyJjIjoxLCJpIjoibm9wZSJ9"} {
		if _, err := fx.svc.List(ctx, fx.alice, bad, 0); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
}

func TestProgressRules(t *testing.T) {
	const dur = 600_000
	type step struct {
		advance time.Duration
		pos     int64
		state   string
		// want after the step: stored user data
		written  bool // the report reached user_data
		position int64
		played   int64
		count    int64
	}
	cases := []struct {
		name  string
		steps []step
	}{
		{"accidental start keeps no resume position", []step{
			{0, 10_000, StatePlaying, true, 0, 0, 0},
		}},
		{"middle is stored", []step{
			{0, 200_000, StatePlaying, true, 200_000, 0, 0},
		}},
		{"throttled within 5 s", []step{
			{0, 200_000, StatePlaying, true, 200_000, 0, 0},
			{time.Second, 201_000, StatePlaying, false, 200_000, 0, 0},
			{3 * time.Second, 204_000, StatePlaying, false, 200_000, 0, 0},
			{2 * time.Second, 206_000, StatePlaying, true, 206_000, 0, 0},
		}},
		{"pause always writes", []step{
			{0, 200_000, StatePlaying, true, 200_000, 0, 0},
			{time.Second, 201_000, StatePaused, true, 201_000, 0, 0},
			{time.Second, 201_000, StatePaused, false, 201_000, 0, 0},
			{time.Second, 202_000, StatePlaying, true, 202_000, 0, 0},
		}},
		{"end zone marks played once per session", []step{
			{0, 200_000, StatePlaying, true, 200_000, 0, 0},
			{10 * time.Second, 560_000, StatePlaying, true, 0, 1, 1},
			{10 * time.Second, 590_000, StatePlaying, true, 0, 1, 1},
			{10 * time.Second, 300_000, StatePlaying, true, 300_000, 1, 1},
			{10 * time.Second, 599_000, StatePaused, true, 0, 1, 1},
		}},
		{"position past the end is clamped", []step{
			{0, 9_000_000, StatePaused, true, 0, 1, 1},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			ctx := context.Background()
			v := fx.create(fx.alice, CreateRequest{})
			if v.DurationMs != dur {
				t.Fatalf("duration %d", v.DurationMs)
			}
			for i, s := range c.steps {
				fx.clock.Add(s.advance)
				before := len(fx.udEvts)
				if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: s.pos, State: s.state}); err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				if wrote := len(fx.udEvts) > before; wrote != s.written {
					t.Fatalf("step %d: written=%v, want %v", i, wrote, s.written)
				}
				played, count, pos, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID)
				if pos != s.position || played != s.played || count != s.count {
					t.Fatalf("step %d: user data pos=%d played=%d count=%d, want %d %d %d", i, pos, played, count, s.position, s.played, s.count)
				}
			}
		})
	}
}

func TestPlayCountedOncePerPlaySession(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	for i := int64(1); i <= 2; i++ {
		v := fx.create(fx.alice, CreateRequest{})
		for range 3 {
			fx.clock.Add(10 * time.Second)
			if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 590_000, State: StatePlaying}); err != nil {
				t.Fatal(err)
			}
		}
		end := int64(595_000)
		if err := fx.svc.Stop(ctx, fx.alice, v.ID, &end); err != nil {
			t.Fatal(err)
		}
		if _, count, _, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID); count != i {
			t.Fatalf("after session %d play_count = %d", i, count)
		}
	}
	// Concurrent end-zone reports in one session still count once.
	v := fx.create(fx.alice, CreateRequest{})
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := StatePlaying
			if i%2 == 0 {
				st = StatePaused
			}
			_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 590_000, State: st})
		}()
	}
	wg.Wait()
	if _, count, _, _ := fx.userData(fx.f.AliceID, fx.f.MatrixID); count != 3 {
		t.Fatalf("play_count %d after concurrent reports, want 3", count)
	}
}

func TestProgressValidationAndEnded(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{})
	for _, r := range []ProgressReport{{PositionMs: -1, State: StatePlaying}, {PositionMs: 1, State: StateStopped}, {PositionMs: 1, State: ""}} {
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, r); !errors.Is(err, ErrInvalid) {
			t.Errorf("progress %+v: %v", r, err)
		}
	}
	for _, id := range []string{"", "nope", strings.ToUpper(v.ID), "00000000-0000-4000-8000-000000000000"} {
		if err := fx.svc.Progress(ctx, fx.alice, id, ProgressReport{State: StatePaused}); !errors.Is(err, ErrNotFound) {
			t.Errorf("progress on %q: %v", id, err)
		}
	}
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	// Stopping or reporting on one's own ended session says it ended.
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("second stop: %v", err)
	}
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 1, State: StatePaused}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("progress after stop: %v", err)
	}
}

func TestSetItemProgress(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	ud, err := fx.svc.SetItemProgress(ctx, fx.alice, fx.f.MatrixID, 3_000_000)
	if err != nil || ud.PositionMs != 3_000_000 {
		t.Fatalf("%+v %v", ud, err)
	}
	if _, err := fx.svc.SetItemProgress(ctx, fx.bob, fx.f.MatrixID, 3_000_000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob: %v", err)
	}
	if _, err := fx.svc.SetItemProgress(ctx, fx.alice, fx.f.SeriesID, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("container: %v", err)
	}
	if len(fx.udEvts) != 1 {
		t.Fatalf("%d user data events, want 1", len(fx.udEvts))
	}
}

// TestEndAuthSessions: auth runs playback's hook inside the transaction
// that deletes the auth session; the play sessions end there, and their
// jobs are deleted and the events fired after the commit.
func TestEndAuthSessions(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	keep := fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID})
	psid, tok := tokenOf(t, v.URL)
	if err := fx.signOut(fx.alice.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("URL of a signed-out device resolves: %v", err)
	}
	fx.drain()
	deleted := fx.w.Counts().Deleted
	for _, j := range jobIDs(v.Session.Plan) {
		if !contains(deleted, j) {
			t.Errorf("job %s not deleted", j)
		}
	}
	for _, j := range jobIDs(keep.Session.Plan) {
		if contains(deleted, j) {
			t.Errorf("job %s of another device deleted", j)
		}
	}
	stopped := false
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == v.ID {
			stopped = e.State == StateEnded
		}
	}
	if !stopped {
		t.Fatal("no stopped event (state ended) for the signed-out device's session")
	}
	// A rolled-back transaction ends nothing and runs no after work.
	before := len(fx.playEvents())
	err := db.Tx(ctx, fx.f.DB, func(tx *sql.Tx) error {
		after, err := fx.svc.EndAuthSessions(ctx, tx, []string{fx.alice2.SessionID})
		if err != nil || after == nil {
			t.Errorf("hook: %v (after %v)", err, after != nil)
		}
		return errors.New("roll back")
	})
	if err == nil || len(fx.playEvents()) != before {
		t.Fatalf("rollback: %v, events %d -> %d", err, before, len(fx.playEvents()))
	}
	if _, err := fx.svc.Get(ctx, fx.alice2, keep.ID); err != nil {
		t.Fatalf("session survived a rolled-back end: %v", err)
	}
}

func TestSweepIdleAndAge(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	idle := fx.create(fx.alice, CreateRequest{})
	busy := fx.create(fx.alice2, CreateRequest{})
	for range 7 {
		fx.clock.Add(5 * time.Minute)
		if err := fx.svc.Progress(ctx, fx.alice2, busy.ID, ProgressReport{PositionMs: 100_000, State: StatePaused}); err != nil {
			t.Fatal(err)
		}
	}
	// Idle for 35 minutes: unusable at once, ended by the sweep.
	psid, tok := tokenOf(t, idle.URL)
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("idle session resolves: %v", err)
	}
	n, err := fx.svc.Sweep(ctx)
	if err != nil || n != 1 {
		t.Fatalf("sweep ended %d (%v), want 1", n, err)
	}
	if r := fx.row(idle.ID); r.EndedAt == nil || r.State != StateEnded {
		t.Fatal("idle session not ended")
	}
	if fx.row(busy.ID).EndedAt != nil {
		t.Fatal("busy session ended")
	}
	// The 24 hour cap ends even an active session.
	for fx.clock.Now().Before(time.UnixMilli(busy.CreatedAt).Add(MaxSessionAge + time.Minute)) {
		fx.clock.Add(20 * time.Minute)
		_ = fx.svc.Progress(ctx, fx.alice2, busy.ID, ProgressReport{PositionMs: 100_000, State: StatePaused})
	}
	if _, err := fx.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.row(busy.ID).EndedAt == nil {
		t.Fatal("session older than 24 h not ended")
	}
	// A day after ending, rows are purged.
	fx.clock.Add(endedRetention + time.Minute)
	if _, err := fx.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Get(ctx, fx.alice, idle.ID); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
		t.Fatalf("ended row not purged: %v", err)
	}
}

// TestMediaKeepAliveCap: media requests keep a session alive only until
// two hours after the last authenticated request about it; then it idles
// out like any other.
func TestMediaKeepAliveCap(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	start := fx.clock.Now()
	for fx.clock.Now().Sub(start) < MediaKeepAlive {
		fx.clock.Add(10 * time.Minute)
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatalf("media requests alone stopped keeping the session alive after %s: %v", fx.clock.Now().Sub(start), err)
		}
	}
	// Past the cap a media request no longer counts: 30 minutes after the
	// cap the session is gone.
	for fx.clock.Now().Sub(start) < MediaKeepAlive+IdleTimeout-time.Minute {
		fx.clock.Add(5 * time.Minute)
		_, _ = fx.svc.ResolveSigned(ctx, psid, tok)
	}
	fx.clock.Add(2 * time.Minute)
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session kept alive past the cap by media requests: %v", err)
	}
	if n, err := fx.svc.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("sweep ended %d (%v)", n, err)
	}

	// An authenticated request (get) re-opens the window.
	w := fx.create(fx.alice, CreateRequest{})
	psid, tok = tokenOf(t, w.URL)
	start = fx.clock.Now()
	for fx.clock.Now().Sub(start) < MediaKeepAlive-10*time.Minute {
		fx.clock.Add(10 * time.Minute)
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fx.svc.Get(ctx, fx.alice, w.ID); err != nil {
		t.Fatal(err)
	}
	for fx.clock.Now().Sub(start) < 2*MediaKeepAlive-20*time.Minute {
		fx.clock.Add(10 * time.Minute)
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatalf("a get did not extend the media window: %v", err)
		}
	}
}

func TestResolveSignedRefusals(t *testing.T) {
	ctx := context.Background()
	type mut func(fx *fixture, v View) (psid, tok string)
	signed := func(fx *fixture, v View) (string, string) { return tokenOf(fx.t, v.URL) }
	cases := []struct {
		name string
		mut  mut
	}{
		{"tampered token", func(fx *fixture, v View) (string, string) {
			p, tk := signed(fx, v)
			b := []byte(tk)
			if b[20] == 'A' {
				b[20] = 'B'
			} else {
				b[20] = 'A'
			}
			return p, string(b)
		}},
		{"other session's token", func(fx *fixture, v View) (string, string) {
			o := fx.create(fx.alice2, CreateRequest{})
			_, tk := signed(fx, o)
			p, _ := signed(fx, v)
			return p, tk
		}},
		{"expired token", func(fx *fixture, v View) (string, string) {
			p, _ := signed(fx, v)
			// A token for this session that expired a second ago.
			return p, fx.svc.signer.Sign(v.ID, fx.clock.Now().Add(-time.Second))
		}},
		{"session past 24 hours", func(fx *fixture, v View) (string, string) {
			p, tk := signed(fx, v)
			for fx.clock.Now().UnixMilli() <= v.ExpiresAt {
				fx.clock.Add(20 * time.Minute)
				_ = fx.svc.Progress(context.Background(), fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused})
			}
			return p, tk
		}},
		{"stopped session", func(fx *fixture, v View) (string, string) {
			_ = fx.svc.Stop(context.Background(), fx.alice, v.ID, nil)
			return signed(fx, v)
		}},
		{"revoked auth session", func(fx *fixture, v View) (string, string) {
			_, _ = fx.f.DB.Exec(`DELETE FROM sessions WHERE id = ?`, fx.alice.SessionID)
			return signed(fx, v)
		}},
		{"disabled user", func(fx *fixture, v View) (string, string) {
			_, _ = fx.f.DB.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, fx.f.AliceID)
			return signed(fx, v)
		}},
		{"library access revoked", func(fx *fixture, v View) (string, string) {
			if err := fx.f.Access.Revoke(context.Background(), access.Actor{UserID: fx.f.AdminID}, fx.f.FilmsShare.ID); err != nil {
				fx.t.Fatal(err)
			}
			return signed(fx, v)
		}},
		{"malformed session id", func(fx *fixture, v View) (string, string) {
			_, tk := signed(fx, v)
			return "../" + v.ID, tk
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			v := fx.create(fx.alice, CreateRequest{})
			psid, tok := c.mut(fx, v)
			if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
				t.Fatalf("resolved: %v", err)
			}
		})
	}
}

func TestDirectFileThroughRoot(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	sess, err := fx.svc.ResolveSigned(ctx, psid, tok)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fx.svc.OpenDirect(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "content of The Matrix (1999)/The Matrix (1999).mkv" || f.ContentType != "video/mp4" {
		t.Fatalf("direct file %q %s", b, f.ContentType)
	}
	if _, err := fx.svc.MasterPlaylist(ctx, sess); !errors.Is(err, ErrNotFound) {
		t.Fatalf("direct session serves a playlist: %v", err)
	}

	// A stored path that leaves the media root (a corrupted row, a
	// symlink planted in the library) is never opened.
	secret := filepath.Join(filepath.Dir(fx.films), "secret.mp4")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(secret) })
	for _, rel := range []string{"../secret.mp4", "../../" + filepath.Base(filepath.Dir(fx.films)) + "/secret.mp4", "/etc/passwd"} {
		if _, err := fx.f.DB.Exec(`UPDATE media_files SET rel_path = ? WHERE id = ?`, rel, fx.directID); err != nil {
			t.Fatal(err)
		}
		if f, err := fx.svc.OpenDirect(ctx, sess); err == nil {
			b, _ := io.ReadAll(f)
			f.Close()
			t.Fatalf("rel_path %q opened: %q", rel, b)
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatalf("rel_path %q: %v", rel, err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(fx.films, "link.mp4")); err == nil {
		_, _ = fx.f.DB.Exec(`UPDATE media_files SET rel_path = 'link.mp4' WHERE id = ?`, fx.directID)
		if f, err := fx.svc.OpenDirect(ctx, sess); err == nil {
			f.Close()
			t.Fatal("a symlink out of the media root was followed")
		}
	}
}

func TestHLSJobLifecycle(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	psid, tok := tokenOf(t, v.URL)
	sess, err := fx.svc.ResolveSigned(ctx, psid, tok)
	if err != nil {
		t.Fatal(err)
	}
	master, err := fx.svc.MasterPlaylist(ctx, sess)
	if err != nil || !strings.Contains(string(master), "v/media.m3u8") || !strings.Contains(string(master), "a1/media.m3u8") {
		t.Fatalf("master %s %v", master, err)
	}
	media, err := fx.svc.MediaPlaylist(ctx, sess, "v")
	if err != nil || strings.Count(string(media), ".m4s") != 100 { // 600 s in 6 s segments
		t.Fatalf("media playlist (%v):\n%s", err, media)
	}
	if _, err := fx.svc.MediaPlaylist(ctx, sess, "se3"); err != nil {
		t.Fatalf("subtitle playlist: %v", err)
	}
	for _, bad := range []string{"a9", "a01", "x", "se4", "s", "a-1", "v/../v"} {
		if _, err := fx.svc.MediaPlaylist(ctx, sess, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("rendition %q: %v", bad, err)
		}
	}

	// The first init creates the job (the worker does not know it yet).
	init, err := fx.svc.Init(ctx, sess, "v")
	if err != nil || string(init) != "init:"+sess.Plan.Jobs["v"] {
		t.Fatalf("init %q %v", init, err)
	}
	req, ok := fx.w.Job(sess.Plan.Jobs["v"])
	if !ok || req.Kind != "video" || !req.TagHVC1 || len(req.SegmentStartsMS) != 100 || req.Root != "films" || req.Group != sess.ID ||
		req.Path != "The Matrix (1999)/The Matrix (1999) - 4K.mkv" {
		t.Fatalf("job request %+v", req)
	}
	body, size, err := fx.svc.Segment(ctx, sess, "a2", 7)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if int64(len(b)) != size || !strings.HasSuffix(string(b), ":7") {
		t.Fatalf("segment %q size %d", b, size)
	}
	if a, _ := fx.w.Job(sess.Plan.Jobs["a2"]); a.Audio == nil || a.Audio.Mode != "eac3" || a.Audio.Channels != 6 {
		t.Fatalf("audio job %+v", a)
	}
	// The worker restarts: the job is re-created once with the same id.
	fx.w.Forget()
	created := len(fx.w.Counts().Created)
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	if c := fx.w.Counts().Created; len(c) != created+1 || c[len(c)-1] != sess.Plan.Jobs["v"] {
		t.Fatalf("created %v", c)
	}
	if _, _, err := fx.svc.Segment(ctx, sess, "v", 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("segment past the end: %v", err)
	}
	// Stopping deletes every job of the session (in the background).
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	fx.drain()
	for r, j := range sess.Plan.Jobs {
		if _, ok := fx.w.Job(j); ok {
			t.Errorf("job of rendition %s survives the stop", r)
		}
	}
	// A worker that is down is retryable, not a missing resource.
	v2 := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	psid, tok = tokenOf(t, v2.URL)
	sess2, _ := fx.svc.ResolveSigned(ctx, psid, tok)
	fx.w.SetErr(errors.New("connection refused"))
	if _, err := fx.svc.Init(ctx, sess2, "v"); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("worker down: %v", err)
	}
	fx.w.SetErr(nil)
}

func TestKeyframeCache(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID})
	if n := fx.w.Counts().Keyframes; n != 1 {
		t.Fatalf("keyframes fetched %d times, want 1", n)
	}
	// A fresh service (a restart) reads the stored index.
	fresh, err := New(Deps{Access: fx.f.Access, DB: fx.f.DB, Library: fx.f.Store, Worker: fx.w, Signer: fx.svc.signer,
		Roots: map[string]string{"films": fx.films}, DataDir: fx.dataDir, Now: fx.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Create(ctx, fx.admin, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}); err != nil {
		t.Fatal(err)
	}
	if n := fx.w.Counts().Keyframes; n != 1 {
		t.Fatalf("keyframes fetched %d times after restart, want 1", n)
	}
	// The file changes on disk: the index is fetched again.
	p := filepath.Join(fx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
	mt := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if n := fx.w.Counts().Keyframes; n != 2 {
		t.Fatalf("keyframes fetched %d times after the file changed, want 2", n)
	}
	var size, mtime int64
	if err := fx.f.DB.QueryRow(`SELECT size, mtime FROM media_keyframes WHERE media_file_id = ?`, fx.hlsFileID).Scan(&size, &mtime); err != nil {
		t.Fatal(err)
	}
	if mtime != mt.UnixMilli() {
		t.Fatalf("cache mtime %d, want %d", mtime, mt.UnixMilli())
	}
	// Corrupt cache rows are discarded, not trusted.
	if _, err := fx.f.DB.Exec(`UPDATE media_keyframes SET times = X'FFFFFFFFFFFFFFFFFFFF'`); err != nil {
		t.Fatal(err)
	}
	fresh2, _ := New(Deps{Access: fx.f.Access, DB: fx.f.DB, Library: fx.f.Store, Worker: fx.w, Signer: fx.svc.signer,
		Roots: map[string]string{"films": fx.films}, DataDir: fx.dataDir, Now: fx.clock.Now})
	if _, err := fresh2.Create(ctx, fx.admin, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}); err != nil {
		t.Fatal(err)
	}
	if n := fx.w.Counts().Keyframes; n != 3 {
		t.Fatalf("keyframes fetched %d times after corruption, want 3", n)
	}
}

func TestSubtitleCache(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	sess, _ := fx.svc.ResolveSigned(ctx, psid, tok)
	var keys []string
	for _, s := range v.SubtitleTracks {
		keys = append(keys, s.Key)
	}
	if len(keys) != 2 || keys[0] != "e2" || keys[1][0] != 'x' {
		t.Fatalf("keys %v", keys)
	}
	for _, k := range keys {
		for range 2 {
			b, err := fx.svc.SubtitleVTT(ctx, sess, k)
			if err != nil || !strings.HasPrefix(string(b), "WEBVTT") {
				t.Fatalf("%s: %q %v", k, b, err)
			}
		}
	}
	// The embedded track came from the one conversion started at create,
	// the sidecar from a call of its own.
	if c := fx.w.Counts(); c.Subtitle != 1 || len(c.SubtitlesReqs) != 1 || len(c.SubtitlesReqs[0].Streams) != 1 || c.SubtitlesReqs[0].Streams[0] != 2 {
		t.Fatalf("worker calls: %d single, plural %+v; want one each", c.Subtitle, c.SubtitlesReqs)
	}
	dir := filepath.Join(fx.dataDir, "subtitles")
	for _, d := range []string{dir, filepath.Join(dir, fx.directID[:2])} {
		st, err := os.Stat(d)
		if err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, st, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(dir, fx.directID[:2]))
	if len(entries) != 2 {
		t.Fatalf("cache holds %d files", len(entries))
	}
	for _, e := range entries {
		info, _ := e.Info()
		if info.Mode().Perm() != 0o600 || !strings.HasPrefix(e.Name(), fx.directID+"-") {
			t.Fatalf("cache file %s mode %o", e.Name(), info.Mode().Perm())
		}
	}
	// A changed sidecar is converted again and the old conversion removed.
	fx.writeFile("The Matrix (1999)/The Matrix (1999).en.srt", "changed and longer content")
	if _, err := fx.svc.SubtitleVTT(ctx, sess, keys[1]); err != nil {
		t.Fatal(err)
	}
	if n := fx.w.Counts().Subtitle; n != 2 {
		t.Fatalf("worker converted %d times after the sidecar changed, want 2", n)
	}
	// A second session on the same file finds the embedded track cached.
	fx.create(fx.alice2, CreateRequest{})
	fx.drain()
	if n := len(fx.w.Counts().SubtitlesReqs); n != 1 {
		t.Fatalf("embedded subtitles converted %d times, want 1", n)
	}
	entries, _ = os.ReadDir(filepath.Join(dir, fx.directID[:2]))
	if len(entries) != 2 {
		t.Fatalf("stale conversions kept: %d files", len(entries))
	}
	for _, bad := range []string{"e4", "e3", "x" + fx.directID, "../e2", "e2/../e2", "", "E2"} {
		if _, err := fx.svc.SubtitleVTT(ctx, sess, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("subtitle key %q: %v", bad, err)
		}
	}
}

// TestHLSFLACJob: a client that lists flac gets the DTS track as a FLAC
// rendition, and the worker is asked for a flac job with the channels and
// no bit rate.
func TestHLSFLACJob(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	caps := appleTVCaps()
	caps.AudioCodecs = append(caps.AudioCodecs, "flac")
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID, Capabilities: caps})
	var got *AudioTrack
	for i := range v.AudioTracks {
		if v.AudioTracks[i].Stream == 2 {
			got = &v.AudioTracks[i]
		}
	}
	// The source's 1.5 Mb/s plus 10%.
	if got == nil || got.Delivery != DeliveryFLAC || got.Codec != "flac" || got.Channels != 6 || got.BitRate != 1_650_000 || got.Atmos {
		t.Fatalf("dts track %+v", got)
	}
	psid, tok := tokenOf(t, v.URL)
	sess, err := fx.svc.ResolveSigned(ctx, psid, tok)
	if err != nil {
		t.Fatal(err)
	}
	master, err := fx.svc.MasterPlaylist(ctx, sess)
	if err != nil || !strings.Contains(string(master), ",fLaC") {
		t.Fatalf("master (%v):\n%s", err, master)
	}
	if _, err := fx.svc.Init(ctx, sess, "a2"); err != nil {
		t.Fatal(err)
	}
	a, ok := fx.w.Job(sess.Plan.Jobs["a2"])
	if !ok || a.Audio == nil || *a.Audio != (worker.HLSAudio{Mode: worker.HLSAudioFLAC, Channels: 6}) {
		t.Fatalf("audio job %+v", a)
	}
}
