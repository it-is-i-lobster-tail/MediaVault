package enroll_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// FuzzRedeemBody throws arbitrary bodies at the redeem handler. Apart from
// the one valid seed, nothing may create a device, and nothing may produce a
// server error.
func FuzzRedeemBody(f *testing.F) {
	f.Add(`{"code":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","csr_pem":""}`)
	f.Add(`{}`)
	f.Add(`{"code":1}`)
	f.Add(`{"code":"x","csr_pem":"-----BEGIN CERTIFICATE REQUEST-----\nMAA=\n-----END CERTIFICATE REQUEST-----\n"}`)
	f.Add(strings.Repeat("{", 1000))
	f.Fuzz(func(t *testing.T, body string) {
		var mods []*enroll.Module
		fx := coretest.New(t, func() []core.Module { m := enroll.New(); mods = append(mods, m); return []core.Module{m} })
		var live *enroll.Module
		for _, m := range mods {
			if m.App() == fx.App {
				live = m
			}
		}
		lab := tlstest.NewLab(t, tlstest.Options{})
		fx.App.C.Enrollment = &core.EnrollmentConfig{Listen: "127.0.0.1:1", EnrollAddress: "127.0.0.1:1", APIAddress: "127.0.0.1:2", PerIPPerMinute: 600, IPFailureLimit: 1000}
		live.SetBundle(lab.Bundle(t))
		h := live.RedeemHandler()
		r := httptest.NewRequest("POST", enroll.RedeemPath, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code >= 500 || w.Code == 200 || w.Code == 201 {
			t.Fatalf("status %d for %q: %s", w.Code, body, w.Body)
		}
		var n int
		if e := fx.App.Read().QueryRow("SELECT count(*) FROM devices WHERE uri LIKE 'urn:neptone:device:%' AND account_id<>'operator'").Scan(&n); e != nil || n != 0 {
			t.Fatalf("device created: %d %v", n, e)
		}
	})
}
