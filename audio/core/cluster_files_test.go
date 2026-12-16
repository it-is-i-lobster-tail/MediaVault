package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestClusterFileGuards(t *testing.T) {
	c := Config{BackupDir: t.TempDir()}
	c.Storage.ActiveActive = true
	a, b := &App{C: c}, &App{C: c}
	ctx := t.Context()
	for _, op := range []func(*App, context.Context) (func(), error){
		(*App).LockPodcastStore,
		func(a *App, ctx context.Context) (func(), error) { return a.lockImport(ctx, "library") },
	} {
		release, err := op(a, ctx)
		if err != nil {
			t.Fatal(err)
		}
		deadline, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		other, err := op(b, deadline)
		cancel()
		release()
		if other != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("parallel owner: %v", err)
		}
		other, err = op(b, ctx)
		if err != nil {
			t.Fatal(err)
		}
		other()
	}
	stream, err := a.GuardPodcastPlayback(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	skip, err := b.GuardPodcastPlayback(ctx, false)
	if skip != nil || err != nil {
		t.Fatalf("expected busy retention to be skipped: %v", err)
	}
	stream()
	evict, err := b.GuardPodcastPlayback(ctx, false)
	if evict == nil || err != nil {
		t.Fatalf("retention after stream: %v", err)
	}
	evict()
}
