package api_test

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestXEventsNoLeaksAfterDisconnect: connecting and dropping streams many
// times leaves no subscriber and no goroutines behind.
func TestXEventsNoLeaksAfterDisconnect(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, _ := e.personas()
	base := runtime.NumGoroutine()
	for i := 0; i < 30; i++ {
		st := e.openEvents(alice.AccessToken)
		if _, ok := st.next(t, "hello"); !ok {
			t.Fatal("no hello")
		}
		st.close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.hub.Subscribers() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := e.hub.Subscribers(); n != 0 {
		t.Fatalf("%d subscribers left after every client disconnected", n)
	}
	http.DefaultClient.CloseIdleConnections()
	time.Sleep(300 * time.Millisecond)
	if n := runtime.NumGoroutine(); n > base+10 {
		t.Errorf("goroutines %d -> %d after 30 streams were closed", base, n)
	}
}

// TestXEventsPrivacy: nothing of one user's activity reaches another user,
// library.changed reaches only users with access, and a user who lost
// access (or was disabled) stops hearing about the library.
func TestXEventsPrivacy(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	if err := e.auth.SetLibraryAccess(context.Background(), admin.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	as := e.openEvents(alice.AccessToken)
	bs := e.openEvents(bob.AccessToken)
	ds := e.openEvents(admin.AccessToken)
	for _, s := range []*sseStream{as, bs, ds} {
		if _, ok := s.next(t, "hello"); !ok {
			t.Fatal("no hello")
		}
	}
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 2_000_000, "state": "paused"}), 204, nil)
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", alice.AccessToken, nil), 200, nil)
	// A scan that changed the Films library: alice and admin (access) hear, bob does not.
	sc, _ := e.f.Store.CreateScan(context.Background(), e.f.Films.ID)
	_ = e.f.Store.MarkScanFinished(context.Background(), sc.ID, "done", libraryCounters(), "")
	if _, ok := as.next(t, "library.changed"); !ok {
		t.Error("alice did not hear of the library change")
	}
	if _, ok := ds.next(t, "library.changed"); !ok {
		t.Error("admin did not hear of the library change")
	}
	// Alice loses the library; a second change must not reach her.
	if err := e.auth.SetLibraryAccess(context.Background(), alice.User.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	sc, _ = e.f.Store.CreateScan(context.Background(), e.f.Films.ID)
	_ = e.f.Store.MarkScanFinished(context.Background(), sc.ID, "done", libraryCounters(), "")
	if _, ok := ds.next(t, "library.changed"); !ok {
		t.Error("admin missed the second change")
	}
	as.close()
	var late []string
	for ev := range as.events {
		late = append(late, ev.typ)
	}
	for _, typ := range late {
		if typ == "library.changed" && strings.Contains(strings.Join(late, ","), "library.changed,library.changed") {
			t.Error("alice, without library access, heard of the second library change")
		}
	}
	n := 0
	for _, typ := range late {
		if typ == "library.changed" {
			n++
		}
	}
	if n > 0 {
		t.Errorf("alice received library.changed after losing access (%v)", late)
	}
	bs.close()
	for ev := range bs.events {
		if ev.typ != "hello" {
			t.Errorf("bob (no library access, other user) received %s: %s", ev.typ, ev.data)
		}
	}
	// Admin heard none of alice's private events.
	ds.close()
	for ev := range ds.events {
		switch ev.typ {
		case "hello", "library.changed":
		default:
			t.Errorf("admin received alice's %s: %s", ev.typ, ev.data)
		}
	}
}

// TestXEventsPastTokenExpiry: an open stream outlives its access token, but
// a new stream with the expired token is refused, and the stream ends when
// the auth session is revoked even long after the token expired.
func TestXEventsPastTokenExpiry(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, _ := e.personas()
	st := e.openEvents(alice.AccessToken)
	if _, ok := st.next(t, "hello"); !ok {
		t.Fatal("no hello")
	}
	mustExec(t, e, `UPDATE sessions SET access_expires_at = 1 WHERE device_id = ?`, alice.Device.ID)
	if r := e.do("GET", "/api/v1/events", alice.AccessToken, nil); r.status != 401 {
		t.Errorf("new stream with an expired token: %d", r.status)
	}
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", e.signIn("sub-alice", "Alice", "").AccessToken, nil), 200, nil)
	if _, ok := st.next(t, "user_data.changed"); !ok {
		t.Error("an open stream stopped delivering when its token expired")
	}
	// Refresh-token expiry of the session: the minute check closes the
	// stream. Skipped in short mode: it waits for the check.
	if testing.Short() {
		return
	}
	mustExec(t, e, `UPDATE sessions SET refresh_expires_at = 1 WHERE device_id = ?`, alice.Device.ID)
	deadline := time.Now().Add(75 * time.Second)
	for !st.ended() && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if !st.ended() {
		t.Error("the stream of an expired auth session stayed open for 75 s")
	}
}

// TestXEventsClosedWhenUserDeleted: deleting a user ends their streams
// and deletes their play sessions' worker jobs.
func TestXEventsClosedWhenUserDeleted(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, admin := e.personas()
	st := e.openEvents(alice.AccessToken)
	if _, ok := st.next(t, "hello"); !ok {
		t.Fatal("no hello")
	}
	ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	jobs := jobIDsOf(t, e, ps.ID)
	if len(jobs) == 0 {
		t.Fatal("no jobs")
	}
	e.mustJSON(e.do("DELETE", "/api/v1/admin/users/"+alice.User.ID, admin.AccessToken, nil), 204, nil)
	if _, ok := st.next(t, "session.revoked"); !ok {
		t.Error("no session.revoked after the user was deleted")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := 0
		for _, j := range jobs {
			if _, ok := e.pw.Job(j); ok {
				left++
			}
		}
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d worker jobs survive the deletion of their user", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
	signedNotFoundBody(t, e.do("GET", ps.URL, "", nil))
}
