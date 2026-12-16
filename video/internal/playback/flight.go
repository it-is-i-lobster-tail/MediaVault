package playback

import (
	"context"
	"sync"
	"time"
)

// Work that reads a whole media file (the keyframe index of a file the
// scan did not index, the embedded subtitles of a file) can take minutes
// on a large file, far longer than a request may wait. It runs once per
// key in the background under the service's lifetime context, never a
// request's, so a client that gives up does not cancel it and every
// request for the same key shares it. A request waits a bounded time and
// otherwise answers ErrPreparing; the result is stored where the next
// request finds it (the database, the subtitle cache), and the flight is
// forgotten once it finishes.

// flight is one run of background work.
type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// flightGroup runs at most one flight per key. Its mutex is held only to
// look up or change the map, never across the work.
type flightGroup[T any] struct {
	mu sync.Mutex
	m  map[string]*flight[T]
}

// start returns the flight for key, starting fn in the background if none
// is running. fn gets the service's lifetime context.
func (g *flightGroup[T]) start(s *Service, key string, fn func(ctx context.Context) (T, error)) *flight[T] {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f, ok := g.m[key]; ok {
		return f
	}
	if g.m == nil {
		g.m = map[string]*flight[T]{}
	}
	f := &flight[T]{done: make(chan struct{})}
	g.m[key] = f
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer func() {
			g.mu.Lock()
			delete(g.m, key)
			g.mu.Unlock()
			close(f.done)
		}()
		f.val, f.err = fn(s.bg)
	}()
	return f
}

// wait waits for f up to d or until ctx ends. ok is false when f did not
// finish in time (the caller answers ErrPreparing); a ctx that ended is
// returned as its error.
func (f *flight[T]) wait(ctx context.Context, d time.Duration) (val T, err error, ok bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-f.done:
		return f.val, f.err, true
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err(), true
	case <-t.C:
		var zero T
		return zero, nil, false
	}
}
