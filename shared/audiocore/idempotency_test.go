package audiocore_test

import (
	"net/http"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// emptyModule registers an idempotent route that answers 204 with no body.
type emptyModule struct {
	app   *audiocore.App
	calls *int
}

func (m *emptyModule) Name() string                { return "idemtest" }
func (m *emptyModule) Open(a *audiocore.App) error { m.app = a; return nil }
func (m *emptyModule) Register(r *audiocore.Router) {
	r.Handle("DELETE", "/idemtest/{id}", audiocore.Listener, m.app.Idempotent(func(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
		*m.calls++
		w.WriteHeader(204)
		return nil
	}))
}

// TestIdempotentEmptyBodyReplays checks that a bodiless response (204) is
// stored and replayed rather than leaving the key in progress.
func TestIdempotentEmptyBodyReplays(t *testing.T) {
	calls := 0
	f := audiocoretest.New(t, func() []audiocore.Module { return []audiocore.Module{&emptyModule{calls: &calls}} })
	h := f.Handler()
	leaf, _ := f.Enroll(t, h, "phone", "alice")
	key := map[string]string{"Idempotency-Key": "0190f3c4-8a2b-7c3d-9e4f-123456789abc"}
	for i, replay := range []string{"", "true"} {
		w := audiocoretest.Serve(h, audiocoretest.Request(leaf, "DELETE", "/v1/idemtest/x", "", key))
		if w.Code != 204 || w.Header().Get("Idempotent-Replayed") != replay {
			t.Fatalf("call %d: %d %q %s", i, w.Code, w.Header().Get("Idempotent-Replayed"), w.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("handler ran %d times", calls)
	}
}
