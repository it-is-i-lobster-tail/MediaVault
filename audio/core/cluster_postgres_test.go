//go:build postgres18 && pg_integration

package core

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
)

// Real independent connections in the isolated PG fixture. Keep one listener
// transaction open across the other's commit, then exercise stream controls.
func TestClusterIsolation(t *testing.T) {
	ctx := t.Context()
	dir := os.Getenv("NEPTONE_TEST_PG_DIR")
	if dir == "" {
		t.Fatal("requires a disposable PostgreSQL harness")
	}
	cfg := pgstore.Config{Engine: "postgresql", Host: "localhost", Port: 5432, Database: "peers", User: "reviewer", RootCA: dir + "/ca.crt", Certificate: dir + "/reviewer.crt", Key: dir + "/reviewer.key", ActiveActive: true}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func() *App {
		a := &App{C: Config{Storage: cfg}, active: map[string]map[uint64]context.CancelFunc{}}
		var e error
		a.db, e = pgstore.Open(ctx, cfg, false, nil)
		must(e)
		t.Cleanup(a.Close)
		a.rd, e = pgstore.Open(ctx, cfg, true, nil)
		must(e)
		return a
	}
	a, b := open(), open()
	exclusive := cfg
	exclusive.ActiveActive = false
	if db, err := pgstore.Open(ctx, exclusive, false, nil); !errors.Is(err, pgstore.ErrInUse) {
		if db != nil {
			db.Close()
		}
		t.Fatalf("legacy exclusive writer admission: %v", err)
	}
	must(a.Write(ctx, func(tx *sql.Tx) error {
		if err := pgstore.Install(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO accounts VALUES('alpha','listener'),('beta','listener');
            INSERT INTO libraries(id) VALUES('demo');
            INSERT INTO grants VALUES('alpha','demo');
            INSERT INTO devices(id,uri,fingerprint,account_id,active) VALUES('device','test','fingerprint','alpha',1)`)
		return err
	}))
	alpha := context.WithValue(ctx, listenerWriteKey{}, "alpha")
	beta := context.WithValue(ctx, listenerWriteKey{}, "beta")
	head := func(want int64) error {
		tx, err := b.rd.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		got, _, err := b.FeedHead(ctx, tx, "book_changes", "alpha")
		if err == nil && got != want {
			t.Errorf("cursor for alpha advanced to %d, want %d", got, want)
		}
		return err
	}
	insert := func(tx *sql.Tx, acct string) error {
		_, err := tx.Exec("INSERT INTO book_changes(library_id,account_id,kind,item_id,at_ns) VALUES('demo',?,'progress','book',10)", acct)
		return err
	}
	must(a.Write(alpha, func(left *sql.Tx) error {
		if err := insert(left, "alpha"); err != nil {
			return err
		}
		if err := b.Write(beta, func(right *sql.Tx) error {
			var ok bool
			for _, query := range []string{"SELECT pg_try_advisory_xact_lock(7101,hashtext('alpha'))", "SELECT pg_try_advisory_xact_lock(709825916427031002)"} {
				if err := right.QueryRow(query).Scan(&ok); err != nil {
					return err
				}
				if ok {
					return errors.New("competing write acquired protected scope")
				}
			}
			return insert(right, "beta")
		}); err != nil {
			return err
		}
		return head(0)
	}))
	must(head(1))
	for _, change := range []string{
		"DELETE FROM grants WHERE account_id='alpha'",
		"UPDATE devices SET active=0 WHERE id='device'",
	} {
		p := Principal{DeviceID: "device", AccountID: "alpha", Expiry: time.Now().Add(time.Minute)}
		stream, done, err := a.AdmitStream(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), p, func(context.Context) (func(), error) { return nil, nil })
		must(err)
		must(b.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(change); return err }))
		select {
		case <-stream.Done():
		case <-time.After(4 * time.Second):
			t.Errorf("remote change failed to interrupt stream: %s", change)
		}
		done()
	}
}
