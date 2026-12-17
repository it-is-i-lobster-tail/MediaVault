package music

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// Reproduce a lost response in a private test fixture. A SQLite trigger models a
// failure of the response journal at the end of the creation transaction.
func TestPlaylistCreationReceiptIsAtomic(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		name := "normal"
		if interrupted {
			name = "missing-receipt"
		}
		t.Run(name, func(t *testing.T) {
			l := newLib(t)
			seed(l)
			l.mustPublish()
			key := "e057e718-ca58-476d-9e44-91a528ccd828"
			header := map[string]string{"Idempotency-Key": key}
			ctx := context.Background()
			exec := func(stmt string, args ...any) {
				t.Helper()
				if err := l.f.App.Write(ctx, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, stmt, args...); return e }); err != nil {
					t.Fatal(err)
				}
			}
			create, drop := audiocoretest.FailingTrigger(l.f.DB, "qa_receipt", "BEFORE UPDATE OF status ON idempotency", "NEW.status>0", "simulated storage error")
			if interrupted {
				for _, q := range create {
					exec(q)
				}
			}
			send := func() int { return l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Receipt test"}`, header).Code }
			first := send()
			if interrupted && first != 500 || !interrupted && first != 201 {
				t.Fatalf("first status %d", first)
			}
			if interrupted {
				for _, q := range drop {
					exec(q)
				}
			}
			// End the normal one-minute wait without altering the stored result or playlist.
			exec("UPDATE idempotency SET created_ns=? WHERE key=?", time.Now().Add(-2*time.Minute).UnixNano(), key)
			retry := send()
			if retry != 201 {
				t.Fatalf("retry status %d", retry)
			}
			replay := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Receipt test"}`, header)
			if replay.Code != 201 || replay.Header().Get("Idempotent-Replayed") != "true" || replay.Header().Get("Location") == "" || replay.Header().Get("ETag") == "" {
				t.Fatalf("missing replay response: %d %v", replay.Code, replay.Header())
			}
			var list struct {
				Playlists []Playlist `json:"playlists"`
			}
			l.get(l.alice, "/v1/me/playlists", 200, &list)
			t.Logf("create %d retry %d playlists %d", first, retry, len(list.Playlists))
			if len(list.Playlists) != 1 {
				t.Errorf("expected 1 playlist after retry, got %d", len(list.Playlists))
			}
		})
	}
}

func TestDurableCreationIdentity(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	const path = "/v1/me/durable/playlists"
	const body = `{"name":"Once"}`
	header := map[string]string{"Idempotency-Key": "0921eed9-41c8-4263-87ff-e7e7fecfffff"}
	if r := l.do(l.alice, "POST", path, body, nil); r.Code != 400 {
		t.Fatal(r.Code)
	}
	first := l.do(l.alice, "POST", path, body, header)
	if first.Code != 201 {
		t.Fatalf("status %d %s", first.Code, first.Body)
	}
	if err := l.f.App.Write(context.Background(), func(tx *sql.Tx) error { _, e := tx.Exec("DELETE FROM idempotency"); return e }); err != nil {
		t.Fatal(err)
	}
	again := l.do(l.alice, "POST", path, body, header)
	loc := first.Header().Get("Location")
	if again.Code != 201 || again.Header().Get("Location") != loc || again.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal(again.Code, again.Header())
	}
	if r := l.do(l.alice, "POST", path, `{"name":"Other"}`, header); r.Code != 422 {
		t.Fatal(r.Code)
	}
	if r := l.do(l.alice, "POST", "/v1/me/playlists", body, header); r.Code != 422 {
		t.Fatal(r.Code)
	}
	if r := l.do(l.alice, "DELETE", loc, "", map[string]string{"If-Match": again.Header().Get("ETag")}); r.Code != 204 {
		t.Fatal(r.Code, r.Body)
	}
	if r := l.do(l.alice, "POST", path, body, header); r.Code != 410 {
		t.Fatal(r.Code, r.Body)
	}
}
