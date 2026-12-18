package librarykeys

import (
	"context"
	"sync"
	"testing"
)

// TestKEKZeroedByCallerRace: each caller gets its own copy of the KEK, so
// zeroing it races with nobody and leaves the cache intact.
func TestKEKZeroedByCallerRace(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "vault")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				k, err := f.k.KEK(ctx, id, 1)
				if err != nil {
					t.Error(err)
					return
				}
				k.Zero()
			}
		}()
	}
	wg.Wait()
}
