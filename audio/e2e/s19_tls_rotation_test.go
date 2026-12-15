//go:build neptone_system

package e2e

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func init() { register(19, "tls_rotation", serial, s19TLSRotation) }

// s19ServerSerial handshakes with the API and returns the server leaf's
// serial number (hex).
func s19ServerSerial(h *harness.H, d *harness.Device) string {
	cfg := transport.StrictClientConfig(&d.Cert, h.ServerPool(), h.Env.ServerName)
	conn, e := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", h.APIAddr(), cfg)
	if e != nil {
		h.T.Errorf("handshake: %v", e)
		return ""
	}
	defer conn.Close()
	return fmt.Sprintf("%x", conn.ConnectionState().PeerCertificates[0].SerialNumber)
}

// s19Issuer returns the serial (hex) of the intermediate in a device chain.
func s19Issuer(h *harness.H, chainPEM string) string {
	chain := parseChain(h.T, chainPEM)
	if len(chain) != 2 {
		h.T.Errorf("chain has %d certificates", len(chain))
		return ""
	}
	return fmt.Sprintf("%x", chain[1].SerialNumber)
}

// s19TLSRotation: rotate the issuing intermediate (in the documented order,
// and once with a mismatched pair in between) and the server certificate on
// the running API while a device keeps calling it.
func s19TLSRotation(h *harness.H) {
	t := h.T
	acct, dev := h.Listener(t, "s19", "lab-long")
	poller := h.Enroll(t, acct, harness.Unique("s19-poller"))
	st0 := h.Op.Get(t, "/v1/admin/status").Want(200).M()
	oldIssuer := s19Issuer(h, dev.ChainPEM)
	oldServer := s19ServerSerial(h, dev)

	h.Step("a second device polls /v1/me throughout; every call must succeed (one transport retry allowed)")
	var stop atomic.Bool
	var calls, failures atomic.Int64
	var failMu sync.Mutex
	var failNotes []string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			r := poller.Get(t, "/v1/me", harness.Quiet(), harness.Timeout(5*time.Second))
			if r.Status == 0 {
				r = poller.Get(t, "/v1/me", harness.Quiet(), harness.Timeout(5*time.Second))
			}
			calls.Add(1)
			if r.Status != 200 {
				failures.Add(1)
				failMu.Lock()
				failNotes = append(failNotes, fmt.Sprintf("%s: %d %v", time.Now().Format("15:04:05.000"), r.Status, r.Err))
				failMu.Unlock()
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	defer func() {
		stop.Store(true)
		wg.Wait()
		h.Logf("poller: %d calls, %d failures", calls.Load(), failures.Load())
		if failures.Load() > 0 {
			t.Errorf("service dropped during rotation: %v", failNotes)
		}
	}()

	h.Step("an idle keep-alive connection is open before the issuer rotation")
	reused := func() bool {
		var got bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { got = i.Reused }})
		dev.Get(t, "/v1/me", harness.Ctx(ctx)).Want(200)
		return got
	}
	reused()

	h.Step("issuer rotation, wrong order: the new key alone is a mismatched pair and is rejected")
	rejected0 := metricCounter(h, "tls_bundle_reload_rejected")
	since := time.Now()
	h.Systool("rotate-issuing", "-days", "25", "-part", "key")
	harness.Eventually(t, 30*time.Second, "the mismatched issuing pair is rejected", func() bool {
		return metricCounter(h, "tls_bundle_reload_rejected") > rejected0
	})
	if st := h.Op.Get(t, "/v1/admin/status").Want(200).M(); st.N("issuing_ca_expiry_unix") != st0.N("issuing_ca_expiry_unix") {
		t.Errorf("issuing_ca_expiry_unix changed to %v after a rejected bundle", st.N("issuing_ca_expiry_unix"))
	}
	rej := false
	for _, ev := range h.LogEvents("api", since) {
		rej = rej || (ev.S("msg") == "tls_bundle_rejected" && strings.HasPrefix(ev.S("reason"), "issuer"))
	}
	if !rej {
		t.Errorf("no tls_bundle_rejected issuer_* log event")
	}
	mid := h.Enroll(t, acct, harness.Unique("s19-mid"))
	if got := s19Issuer(h, mid.ChainPEM); got != oldIssuer {
		t.Errorf("enrollment during the rejected rotation used issuer %s, want the old %s", got, oldIssuer)
	}

	h.Step("install the matching certificate: the new intermediate takes over within 10 s; connections stay open")
	since = time.Now()
	parts := strings.Fields(h.Systool("rotate-issuing", "-part", "cert"))
	if len(parts) != 2 {
		t.Fatalf("rotate-issuing output %v", parts)
	}
	newIssuer, newExpiry := parts[0], parts[1]
	harness.Eventually(t, 30*time.Second, "issuing_ca_expiry_unix = "+newExpiry, func() bool {
		return fmt.Sprintf("%.0f", h.Op.Get(t, "/v1/admin/status", harness.Quiet()).M().N("issuing_ca_expiry_unix")) == newExpiry
	})
	if !reused() {
		t.Errorf("an issuer-only rotation closed the open keep-alive connection")
	}
	kept := false
	for _, ev := range h.LogEvents("api", since) {
		if ev.S("msg") == "tls_bundle_rotated" {
			kept = !ev.B("connections_closed")
		}
	}
	if !kept {
		t.Errorf("no tls_bundle_rotated connections_closed=false event")
	}
	fresh := h.Enroll(t, acct, harness.Unique("s19-new"))
	if got := s19Issuer(h, fresh.ChainPEM); got != newIssuer {
		t.Errorf("new enrollment issuer %s, want %s", got, newIssuer)
	}
	if limit, _ := strconv.ParseInt(newExpiry, 10, 64); fresh.NotAfter > limit {
		t.Errorf("new leaf notAfter %d beyond the new intermediate's %d", fresh.NotAfter, limit)
	}
	dev.Get(t, "/v1/me").Want(200) // leaves from the old intermediate keep working
	fresh.Get(t, "/v1/me").Want(200)
	mid.Get(t, "/v1/me").Want(200)
	r := dev.Post(t, "/v1/me/certificate", renewCSR(t, mustKey(t))).Want(201).M()
	if got := s19Issuer(h, r.S("certificate_chain_pem")); got != newIssuer {
		t.Errorf("renewal issued under %s, want the new intermediate %s", got, newIssuer)
	}

	h.Step("server certificate rotation: new handshakes see the new leaf; open connections close; service continues")
	since = time.Now()
	newServer := strings.TrimSpace(h.Systool("rotate-server", "-name", h.Env.ServerName, "-hours", "200"))
	harness.Eventually(t, 30*time.Second, "the API presents server certificate "+newServer, func() bool {
		return s19ServerSerial(h, dev) == newServer
	})
	if newServer == oldServer {
		t.Errorf("server serial unchanged")
	}
	closed := false
	for _, ev := range h.LogEvents("api", since) {
		closed = closed || (ev.S("msg") == "tls_bundle_rotated" && ev.B("connections_closed"))
	}
	if !closed {
		t.Errorf("no tls_bundle_rotated connections_closed=true event after the server certificate changed")
	}
	st := h.Op.Get(t, "/v1/admin/status").Want(200).M()
	if st.N("certificate_expiry_unix") == st0.N("certificate_expiry_unix") {
		t.Errorf("certificate_expiry_unix unchanged after rotation: %v", st.N("certificate_expiry_unix"))
	}
	for _, d := range []*harness.Device{dev, fresh, mid} {
		d.Get(t, "/v1/me").Want(200)
	}
	// The QR pin is the server root, not the leaf: enrollment still works.
	h.Enroll(t, acct, harness.Unique("s19-after"))
}
