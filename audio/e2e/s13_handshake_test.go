//go:build neptone_system

package e2e

import (
	"crypto/tls"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

func init() { register(13, "handshake_matrix", parallel, s13Handshake) }

// s13Handshake: the strict transport profile on all three listeners
// (internal/transport/tlstest refusal suite), plus the main listener's root
// and identity separation with certificates minted under the stack's own
// roots.
func s13Handshake(h *harness.H) {
	t := h.T
	acct, dev := h.Listener(t, "s13", "books-main")
	_ = acct

	h.Step("certificates under the real roots with the wrong identity, key type or binding")
	mint := func(root, key, uri string) tls.Certificate {
		c, _ := mintCert(h, root, key, uri, -time.Hour, 12*time.Hour)
		return c
	}
	label := harness.Unique("s13-rogue")
	wrong := map[string]tls.Certificate{
		"device_uri_under_operator_root":   mint("operator", "mldsa65", "urn:neptone:device:"+label),
		"operator_uri_under_listener_root": mint("listener", "mldsa65", "urn:neptone:operator:operator"),
		"operator_uri_under_issuing":       mint("issuing", "mldsa65", "urn:neptone:operator:operator"),
		"console_uri_under_issuing":        mint("issuing", "mldsa65", "urn:neptone:console:console"),
		"bound_device_uri_other_key":       mint("issuing", "mldsa65", dev.URI),
		"unbound_device_under_issuing":     mint("issuing", "mldsa65", "urn:neptone:device:"+label),
		"unbound_device_under_listener":    mint("listener", "mldsa65", "urn:neptone:device:"+label),
		"collector_uri_under_issuing":      mint("issuing", "mldsa65", "urn:neptone:collector:"+label),
	}
	for name, c := range wrong {
		cl := h.DeviceClient("s13-"+name, c)
		r := cl.Get(t, "/v1/me", harness.NoContract())
		cl.Close()
		switch {
		case r.Err != nil:
			h.Logf("%s: refused at the handshake (%v)", name, r.Err)
		case r.IsProblem(403, "device_denied"):
			h.Logf("%s: 403 device_denied", name)
		default:
			t.Errorf("%s: %s, want a handshake refusal or 403 device_denied", name, r)
		}
	}

	h.Step("refusal suite: main listener (strict mTLS)")
	rogue := tlstest.NewLab(t, tlstest.Options{})
	refused := map[string]tls.Certificate{
		"device_under_foreign_listener_root":   rogue.Listener(t, dev.URI).TLS,
		"operator_under_foreign_operator_root": rogue.Operator(t, "urn:neptone:operator:operator").TLS,
		"device_under_foreign_issuing":         tlstest.Client(t, rogue.Issuing, rogue.IssuingKey, dev.URI, rogue.Issuing).TLS,
		"redeemed_leaf_without_intermediate":   {Certificate: dev.Cert.Certificate[:1], PrivateKey: dev.Cert.PrivateKey},
		"p256_leaf_under_real_issuing":         mint("issuing", "p256", "urn:neptone:device:"+label+"-p256"),
		"mldsa44_leaf_under_real_issuing":      mint("issuing", "mldsa44", "urn:neptone:device:"+label+"-44"),
		"mldsa87_leaf_under_real_issuing":      mint("issuing", "mldsa87", "urn:neptone:device:"+label+"-87"),
		"expired_leaf_under_real_issuing":      expiredCert(h, label),
	}
	cert := dev.Cert
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "main_listener", Addr: h.APIAddr(), ServerName: h.Env.ServerName, Roots: h.ServerPool(),
		ClientCert: &cert, ClientAuth: true, RefusedClientCerts: refused, Pace: 100 * time.Millisecond})

	h.Step("refusal suite: enrollment listener (no client certificate)")
	// Exclusive: parallel scenarios' redemptions from the host share the
	// listener's 4-new-connections-per-second budget for this source.
	h.ExclusiveEnrollmentListener(func() {
		tlstest.RunRefusalSuite(t, tlstest.Target{Name: "enrollment_listener", Addr: h.EnrollAddr(), ServerName: h.Env.ServerName, Roots: h.ServerPool(),
			Pace: 400 * time.Millisecond})
	})

	h.Step("refusal suite: console listener (browser-facing P-384, X25519MLKEM768 only)")
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "console_listener", Addr: h.ConsoleAddr(), ServerName: h.Env.ServerName, Roots: h.ConsoleCA(),
		Browser: true, Pace: 50 * time.Millisecond})

	h.Step("role separation on the console: an API credential is not a browser credential")
	// The console requests no client certificate: presenting the operator's
	// API credential changes nothing, and the console CA does not anchor the
	// API's server certificate (nor the reverse).
	cfg := h.ConsoleTLS()
	cfg.RootCAs = h.ServerPool()
	if _, e := tlstest.Attempt(h.ConsoleAddr(), cfg); e == nil {
		t.Errorf("the console's certificate verifies against the API server root")
	}
	api := &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, RootCAs: h.ConsoleCA(), ServerName: h.Env.ServerName, Certificates: []tls.Certificate{cert}}
	if _, e := tlstest.Attempt(h.APIAddr(), api); e == nil {
		t.Errorf("the API's certificate verifies against the console CA")
	}
}

func expiredCert(h *harness.H, label string) tls.Certificate {
	c, _ := mintCert(h, "issuing", "mldsa65", "urn:neptone:device:"+label+"-expired", -2*time.Hour, -time.Hour)
	return c
}
