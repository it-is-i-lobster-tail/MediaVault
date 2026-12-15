package core_test

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
)

// Concurrent first uses of a renewed key all succeed: the first activates
// it, the others find it already current (they used to get 403
// device_denied). The old key is refused afterwards and is in the key
// history exactly once.
func TestConcurrentFirstUseOfRenewedKey(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := coretest.New(t, func() []core.Module { return nil })
		h := f.App.Handler()
		old, device := f.Enroll(t, h, "phone", "alice")
		var oldFP string
		if e := f.App.Read().QueryRow("SELECT fingerprint FROM devices WHERE id=?", device).Scan(&oldFP); e != nil {
			t.Fatal(e)
		}
		renewed, fp := coretest.Device(t, "phone") // same identity, new key
		now := time.Now()
		if e := f.App.Write(t.Context(), func(tx *sql.Tx) error {
			_, e := tx.Exec("UPDATE device_state SET next_fingerprint=?, next_created=?, next_not_after=? WHERE device_id=?", fp, now.Unix(), now.Add(24*time.Hour).Unix(), device)
			return e
		}); e != nil {
			t.Fatal(e)
		}
		const n = 16
		codes := make([]int, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = coretest.Serve(h, coretest.Request(renewed, "GET", "/v1/libraries", "", nil)).Code
			}()
		}
		close(start)
		wg.Wait()
		for i, c := range codes {
			if c != 200 {
				t.Fatalf("round %d: concurrent first use %d got %d (all %v)", round, i, c, codes)
			}
		}
		var cur string
		var retired, audits int
		if e := f.App.Read().QueryRow("SELECT fingerprint FROM devices WHERE id=?", device).Scan(&cur); e != nil {
			t.Fatal(e)
		}
		_ = f.App.Read().QueryRow("SELECT count(*) FROM retired_keys WHERE fingerprint=?", oldFP).Scan(&retired)
		if e := f.App.Read().QueryRow("SELECT count(*) FROM audit WHERE operation='renewal-activated' AND target=?", device).Scan(&audits); e != nil {
			t.Fatal(e)
		}
		if cur != fp || retired != 1 {
			t.Fatalf("after activation: current %s (want %s), old key retired %d", cur, fp, retired)
		}
		if audits != 1 {
			t.Fatalf("activation audited %d times", audits)
		}
		if w := coretest.Serve(h, coretest.Request(old, "GET", "/v1/libraries", "", nil)); w.Code != 403 {
			t.Fatalf("old key after activation: %d", w.Code)
		}
	}
}
