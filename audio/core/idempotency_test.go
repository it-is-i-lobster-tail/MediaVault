package core_test

import (
	"net/http"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
)

// emptyModule registers an idempotent route that answers 204 with no body.
type emptyModule struct {
	app   *core.App
	calls *int
}

func (m *emptyModule) Name() string                 { return "idemtest" }
func (m *emptyModule) Migrations() []core.Migration { return nil }
func (m *emptyModule) Open(a *core.App) error       { m.app = a; return nil }
func (m *emptyModule) Register(r *core.Router) {
	r.Handle("DELETE", "/idemtest/{id}", core.Listener, m.app.Idempotent(func(w http.ResponseWriter, r *http.Request, p core.Principal) error {
		*m.calls++
		w.WriteHeader(204)
		return nil
	}))
}

// TestIdempotentEmptyBodyReplays checks that a bodiless response (204) is
// stored and replayed rather than leaving the key in progress.
func TestIdempotentEmptyBodyReplays(t *testing.T) {
	calls := 0
	f := coretest.New(t, func() []core.Module { return []core.Module{&emptyModule{calls: &calls}} })
	h := f.App.Handler()
	leaf, _ := f.Enroll(t, h, "phone", "alice")
	key := map[string]string{"Idempotency-Key": "0190f3c4-8a2b-7c3d-9e4f-123456789abc"}
	for i, replay := range []string{"", "true"} {
		w := coretest.Serve(h, coretest.Request(leaf, "DELETE", "/v1/idemtest/x", "", key))
		if w.Code != 204 || w.Header().Get("Idempotent-Replayed") != replay {
			t.Fatalf("call %d: %d %q %s", i, w.Code, w.Header().Get("Idempotent-Replayed"), w.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("handler ran %d times", calls)
	}
}
