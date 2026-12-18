package blobs

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

func TestRetireMidPublishFailsIt(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	g := &gate{Store: f.fs, started: make(chan struct{}), release: make(chan struct{})}
	r := req(lib, plain(t, 1024))
	r.StagingTTL = 150 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := f.with(g).Publish(context.Background(), r); done <- err }()
	<-g.started
	var id string
	if err := f.d.QueryRow(`SELECT id FROM blobs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, id, time.Hour) }); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errNotStaging) {
			t.Fatalf("publish: %v, want the row-left-staging error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("renewal did not cancel the publish")
	}
	if got := f.states(t); got[Retired] != 1 || len(got) != 1 {
		t.Fatalf("states %v, want one retired row", got)
	}
}
