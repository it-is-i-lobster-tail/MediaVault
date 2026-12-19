package auth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// The grace for a replaced access token is for one session only and dies
// with it, whichever way the session ends.

func graceRefresh(t *testing.T, e *env, ts auth.TokenSet) auth.TokenSet {
	t.Helper()
	next, err := e.s.Refresh(context.Background(), ts.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func graceWant(t *testing.T, e *env, label, tok string, ok bool) {
	t.Helper()
	_, err := e.s.Authenticate(context.Background(), tok)
	if ok && err != nil {
		t.Fatalf("%s: refused: %v", label, err)
	}
	if !ok && !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("%s: accepted (%v)", label, err)
	}
}

func TestSecGraceEndsWithANewSignInOnTheSameDevice(t *testing.T) {
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	ts2 := graceRefresh(t, e, ts1)
	graceWant(t, e, "previous token before the new sign-in", ts1.AccessToken, true)
	ts3 := e.login("u1", nil, ts1.DeviceID)
	if ts3.DeviceID != ts1.DeviceID || ts3.SessionID == ts1.SessionID {
		t.Fatalf("expected the same device and a new session: %+v vs %+v", ts3, ts1)
	}
	graceWant(t, e, "previous token of the replaced session", ts1.AccessToken, false)
	graceWant(t, e, "current token of the replaced session", ts2.AccessToken, false)
	graceWant(t, e, "new session", ts3.AccessToken, true)
	if n := e.count(`SELECT COUNT(*) FROM sessions WHERE device_id = ?`, ts1.DeviceID); n != 1 {
		t.Fatalf("%d sessions on the device", n)
	}
}

func TestSecGraceEndsWithDeviceRemoval(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	ts2 := graceRefresh(t, e, ts1)
	graceWant(t, e, "previous token", ts1.AccessToken, true)
	if err := e.s.RevokeDevice(ctx, e.principal(ts2), ts1.DeviceID); err != nil {
		t.Fatal(err)
	}
	graceWant(t, e, "previous token", ts1.AccessToken, false)
	graceWant(t, e, "current token", ts2.AccessToken, false)
}

func TestSecGraceEndsWhenAnAdminDisablesTheUserFromAnotherSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	tsU := e.login("u1", nil, "")
	tsU2 := graceRefresh(t, e, tsU)
	tsA := e.login("admin", nil, "")
	disabled := true
	if _, err := e.s.UpdateUser(ctx, tsU.UserID, auth.UserPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	graceWant(t, e, "previous token", tsU.AccessToken, false)
	graceWant(t, e, "current token", tsU2.AccessToken, false)
	graceWant(t, e, "other user's session", tsA.AccessToken, true)
}

// A replaced token belongs to its own session: it never authenticates as
// another session, and another session's refresh does not touch it.
func TestSecGraceIsPerSession(t *testing.T) {
	e := newEnv(t, envOpts{})
	a1 := e.login("userA", nil, "")
	b1 := e.login("userB", nil, "")
	a2 := graceRefresh(t, e, a1)
	pa, err := e.s.Authenticate(context.Background(), a1.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if pa.SessionID != a1.SessionID || pa.UserID != a1.UserID || pa.DeviceID != a1.DeviceID {
		t.Fatalf("previous token of A resolves to %+v, want A's session", pa)
	}
	if pa.SessionID == b1.SessionID || pa.UserID == b1.UserID {
		t.Fatalf("previous token of A resolves to B: %+v", pa)
	}
	// B refreshes and then lets its grace run out; A's grace is unaffected.
	b2 := graceRefresh(t, e, b1)
	graceWant(t, e, "B previous", b1.AccessToken, true)
	graceWant(t, e, "A previous", a1.AccessToken, true)
	e.clk.add(auth.AccessGrace)
	graceWant(t, e, "B previous after grace", b1.AccessToken, false)
	graceWant(t, e, "A previous after grace", a1.AccessToken, false)
	graceWant(t, e, "A current", a2.AccessToken, true)
	graceWant(t, e, "B current", b2.AccessToken, true)
	// Each session holds only its own previous hash.
	if n := e.count(`SELECT COUNT(*) FROM sessions WHERE prev_access_hash IS NOT NULL`); n != 2 {
		t.Fatalf("%d sessions hold a previous access hash, want 2", n)
	}
	if n := e.count(`SELECT COUNT(DISTINCT prev_access_hash) FROM sessions`); n != 2 {
		t.Fatalf("previous access hashes not distinct: %d", n)
	}
}

// A session that never refreshed has no previous token: the columns stay
// NULL and nothing but its current token authenticates.
func TestSecGraceNeverRefreshedSessionBehavesAsBefore(t *testing.T) {
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	if n := e.count(`SELECT COUNT(*) FROM sessions WHERE prev_access_hash IS NULL AND prev_access_until IS NULL AND prev_refresh_hash IS NULL`); n != 1 {
		t.Fatalf("a fresh session has previous columns set (%d null rows)", n)
	}
	graceWant(t, e, "current token", ts.AccessToken, true)
	// A refresh token is not an access token and never matches the NULL columns.
	graceWant(t, e, "refresh token as access token", ts.RefreshToken, false)
	other := e.login("u2", nil, "")
	graceWant(t, e, "other session", other.AccessToken, true)
	// Its own expiry still ends it, with the expired answer.
	e.clk.add(auth.AccessTTL)
	if _, err := e.s.Authenticate(context.Background(), ts.AccessToken); !errors.Is(err, auth.ErrTokenExpired) {
		t.Fatalf("expired token: %v", err)
	}
}

// A token already past its own expiry when the refresh arrives gets no grace.
func TestSecGraceNotGrantedToAnExpiredToken(t *testing.T) {
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	e.clk.add(auth.AccessTTL + 5*time.Second)
	if _, err := e.s.Authenticate(context.Background(), ts1.AccessToken); !errors.Is(err, auth.ErrTokenExpired) {
		t.Fatalf("before refresh: %v", err)
	}
	ts2 := graceRefresh(t, e, ts1)
	if _, err := e.s.Authenticate(context.Background(), ts1.AccessToken); !errors.Is(err, auth.ErrTokenExpired) {
		t.Fatalf("expired token after refresh: %v, want ErrTokenExpired", err)
	}
	graceWant(t, e, "new token", ts2.AccessToken, true)
	// Exactly at its expiry at refresh time: still none.
	e2 := newEnv(t, envOpts{})
	a1 := e2.login("u1", nil, "")
	e2.clk.t = time.UnixMilli(a1.AccessExpiresAt)
	graceRefresh(t, e2, a1)
	graceWant(t, e2, "token refreshed at its expiry instant", a1.AccessToken, false)
}

// The previous token carries the same principal as before the refresh, no more.
func TestSecGracePrincipalIsTheSame(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	before, err := e.s.Authenticate(ctx, ts1.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	ts2 := graceRefresh(t, e, ts1)
	prev, err := e.s.Authenticate(ctx, ts1.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := e.s.Authenticate(ctx, ts2.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if prev != before || cur != before {
		t.Fatalf("principals differ:\nbefore %+v\nprev   %+v\ncur    %+v", before, prev, cur)
	}
	if before.SignInMethod == "" {
		t.Fatal("no sign-in method in the principal")
	}
	// Rights follow the user, not the token: an admin change shows on the
	// previous token too (no stale copy of IsAdmin is kept).
	yes := true
	if _, err := e.s.UpdateUser(ctx, ts1.UserID, auth.UserPatch{IsAdmin: &yes, AllLibraries: &yes}); err != nil {
		t.Fatal(err)
	}
	prev, err = e.s.Authenticate(ctx, ts1.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ = e.s.Authenticate(ctx, ts2.AccessToken)
	if prev.IsAdmin != cur.IsAdmin || prev.AllLibraries != cur.AllLibraries {
		t.Fatalf("previous token has stale rights: %+v vs %+v", prev, cur)
	}
}

// The old refresh token presented inside the grace kills the new and the
// previous access token at once, and removes the session.
func TestSecGraceReuseInsideTheGraceEndsBothAtOnce(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	ts2 := graceRefresh(t, e, ts1)
	e.clk.add(2 * time.Second)
	graceWant(t, e, "previous inside the grace", ts1.AccessToken, true)
	e.resetRevoked()
	if _, err := e.s.Refresh(ctx, ts1.RefreshToken, ""); !errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("reuse: %v", err)
	}
	graceWant(t, e, "previous", ts1.AccessToken, false)
	graceWant(t, e, "current", ts2.AccessToken, false)
	if _, err := e.s.Refresh(ctx, ts2.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh with the new refresh token after reuse: %v", err)
	}
	if n := e.count(`SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("%d sessions left", n)
	}
	if ev := e.revokedEvents(); len(ev) != 1 || ev[0].session != ts1.SessionID {
		t.Fatalf("revoked events: %+v", ev)
	}
}

// A refresh that lost a race (two requests with the same refresh token)
// must not hand a grace to anyone: the loser is reuse and ends everything.
func TestSecGraceConcurrentRefreshSameToken(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{file: true})
	ts1 := e.login("u1", nil, "")
	var wg sync.WaitGroup
	res := make([]error, 2)
	out := make([]auth.TokenSet, 2)
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i], res[i] = e.s.Refresh(ctx, ts1.RefreshToken, "")
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range res {
		if err == nil {
			ok++
		}
	}
	if ok == 0 || ok > 1 {
		t.Fatalf("results %v", res)
	}
	// Whatever happened, at most the old token and one new token work.
	n := 0
	for _, tok := range []string{ts1.AccessToken, out[0].AccessToken, out[1].AccessToken} {
		if tok == "" {
			continue
		}
		if _, err := e.s.Authenticate(ctx, tok); err == nil {
			n++
		}
	}
	if n > 2 {
		t.Fatalf("%d access tokens accepted for one session", n)
	}
}

// Requests in flight with the old token while a refresh happens are not
// refused; run with -race.
func TestSecGraceRequestsInFlightDuringRefresh(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{file: true})
	ts := e.login("u1", nil, "")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
					select {
					case errs <- err:
					default:
					}
					return
				}
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	next, err := e.s.Refresh(ctx, ts.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("request in flight during refresh refused: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, next.AccessToken); err != nil {
		t.Fatal(err)
	}
}

// Nothing about the new path puts a token or its hash in a log line.
func TestSecGraceLogsNothingSensitive(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	lw := &lockedWriter{w: &buf}
	e := newEnv(t, envOpts{log: slog.New(slog.NewTextHandler(lw, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	ts1 := e.login("u1", nil, "")
	ts2 := graceRefresh(t, e, ts1)
	_, _ = e.s.Authenticate(ctx, ts1.AccessToken)
	e.clk.add(auth.AccessGrace)
	_, _ = e.s.Authenticate(ctx, ts1.AccessToken)
	_, _ = e.s.Refresh(ctx, ts1.RefreshToken, "")
	_, _ = e.s.Authenticate(ctx, ts2.AccessToken)
	lw.mu.Lock()
	logged := buf.String()
	lw.mu.Unlock()
	for _, tok := range []string{ts1.AccessToken, ts2.AccessToken, ts1.RefreshToken, ts2.RefreshToken} {
		if strings.Contains(logged, tok) {
			t.Fatal("a token was logged")
		}
	}
	sum := sha256.Sum256([]byte(ts1.AccessToken))
	if strings.Contains(logged, hex.EncodeToString(sum[:])) {
		t.Fatal("a token hash was logged")
	}
}

// The lookup of every request uses the two unique indexes on the session
// table, not a scan of it.
func TestSecAuthenticateAccessQueryIsIndexed(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	for i := 0; i < 30; i++ {
		ts := e.login(fmt.Sprintf("u%d", i), nil, "")
		graceRefresh(t, e, ts)
	}
	const q = `SELECT s.id, s.device_id, s.user_id, s.access_hash, s.access_expires_at, s.prev_access_until, s.sign_in_method,
       u.is_admin, u.all_libraries, u.disabled, d.last_seen_at,
       (SELECT revision FROM access_state WHERE id = 1) AS access_revision
FROM sessions s
JOIN users u ON u.id = s.user_id
JOIN devices d ON d.id = s.device_id
WHERE s.access_hash = ?1 OR s.prev_access_hash = ?1`
	h := hashOf("x")
	var plan strings.Builder
	if db.DialectOf(e.db) == db.SQLite {
		rows, err := e.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, h)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
	} else {
		tx, err := e.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		// Tiny tables prefer a scan on Postgres whatever the indexes are.
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.QueryContext(ctx, "EXPLAIN "+q, h)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
	}
	t.Logf("plan:\n%s", plan.String())
	p := plan.String()
	if strings.Contains(p, "SCAN s") || strings.Contains(p, "SCAN sessions") || strings.Contains(p, "Seq Scan on sessions") {
		t.Fatalf("the lookup scans sessions:\n%s", p)
	}
	if !strings.Contains(p, "access_hash") || !strings.Contains(p, "prev_access_hash") {
		t.Fatalf("the plan does not use both hash indexes:\n%s", p)
	}
}

func hashOf(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}
