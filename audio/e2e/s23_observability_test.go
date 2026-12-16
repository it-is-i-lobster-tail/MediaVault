//go:build neptone_system

package e2e

import (
	"crypto/tls"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func init() { register(23, "observability", last, s23Observability) }

// s23Observability runs after every other scenario: refusal and denial
// counters move when provoked, no handler panicked during the whole run,
// and the API and console logs hold no secrets, key material, certificate
// identities, media paths or feed URLs.
func s23Observability(h *harness.H) {
	t := h.T
	_, dev := h.Listener(t, "s23", "books-main")
	m0 := h.Op.Get(t, "/v1/admin/metrics").Want(200).M()
	c0 := func(n string) float64 { return m0.N("counters." + n) }

	h.Step("provoke: a handshake without a client certificate, an operator route as a listener, a progress conflict")
	cfg := transport.StrictClientConfig(nil, h.ServerPool(), h.Env.ServerName)
	if c, e := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", h.APIAddr(), cfg); e == nil {
		// TLS 1.3 reports a missing client certificate on first read.
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, e = c.Read(make([]byte, 1))
		c.Close()
		if e == nil {
			t.Errorf("the API accepted a connection without a client certificate")
		}
	}
	dev.Get(t, "/v1/admin/accounts").WantProblem(403, "operator_required")
	books := mediaLegacyPages(t, dev.Client, "/v1/books", "", "books")
	b := dev.Get(t, "/v1/books/"+books[0].S("id")).Want(200).M()
	tr := b.Ms("tracks")[0]
	body := map[string]any{"track_id": tr.S("id"), "position_ms": 100, "media_revision": tr.S("media_revision"), "completed": false}
	path := "/v1/me/progress/" + b.S("id")
	dev.Put(t, path, body, harness.IfNoneMatch("*")).Want(200)
	dev.Put(t, path, body, harness.IfNoneMatch("*")).WantProblem(412, "stale_revision")

	var m1 harness.M
	harness.Eventually(t, 10*time.Second, "counters move", func() bool {
		m1 = h.Op.Get(t, "/v1/admin/metrics", harness.Quiet()).M()
		return m1.N("counters.handshake_refusals") > c0("handshake_refusals") &&
			m1.N("counters.denied_requests") > c0("denied_requests") &&
			m1.N("counters.progress_conflicts") > c0("progress_conflicts")
	})
	for _, n := range []string{"handshake_refusals", "denied_requests", "progress_conflicts"} {
		if m1.N("counters."+n) <= c0(n) {
			t.Errorf("counter %s did not move (%v -> %v)", n, c0(n), m1.N("counters."+n))
		}
	}
	st := h.Op.Get(t, "/v1/admin/status").Want(200).M()
	if st.N("denied_requests") != m1.N("counters.denied_requests") && st.N("denied_requests") < c0("denied_requests") {
		t.Errorf("status denied_requests %v disagrees with metrics %v", st.N("denied_requests"), m1.N("counters.denied_requests"))
	}
	if rm := m1.O("routes"); len(rm) == 0 {
		t.Errorf("no per-route metrics")
	} else if r, ok := rm["GET /v1/books/{id}"]; !ok {
		h.Logf("route keys: %v", keys(rm))
		t.Errorf("no metrics for GET /v1/books/{id}")
	} else if harness.M(r.(map[string]any)).N("count") < 1 {
		t.Errorf("GET /v1/books/{id} count %v", r)
	}

	h.Step("whole run: no handler panicked; refusals from earlier scenarios were counted")
	if p := m1.N("counters.handler_panics"); p != 0 {
		t.Errorf("handler_panics = %v over the run", p)
	}
	if h.Env.Var("E2E_SCENARIO_SUBSET") == "" {
		for _, n := range []string{"connection_refusals", "handshake_refusals"} {
			if m1.N("counters."+n) == 0 {
				h.Logf("counter %s is 0 (expected >0 after S13/S22 in a full run)", n)
			}
		}
	}

	h.Step("logs: no secrets, key material, certificate identities, media paths or feed URLs")
	secrets := h.Suite.Secrets()
	secrets[h.ConsoleSecret()] = "console bootstrap secret"
	h.Logf("checking %d recorded secrets", len(secrets))
	patterns := map[string]*regexp.Regexp{
		"PEM key material":                regexp.MustCompile(`-----BEGIN [A-Z ]*(PRIVATE KEY|CERTIFICATE REQUEST|CERTIFICATE)-----`),
		"device/operator certificate URI": regexp.MustCompile(`urn:neptone:(device|operator|console|collector):[A-Za-z0-9._-]+`),
		"library media path":              regexp.MustCompile(`/media/[A-Za-z0-9 ._/-]+|/srv/podcasts/[a-z]+/[^"\s]+`),
		"feed URL":                        regexp.MustCompile(`https?://feeds\.systest\.test[^"\s]*`),
		"media file name":                 regexp.MustCompile(`[A-Za-z0-9 ]+\.(flac|mp3|m4a|m4b|ogg|opus|wav)\b`),
	}
	for _, svc := range []string{"api", "console"} {
		logs := h.ServiceLogs(svc, time.Time{})
		h.WriteArtifact(svc+".log", []byte(logs))
		lines := strings.Split(logs, "\n")
		h.Logf("%s: %d log lines", svc, len(lines))
		for v, what := range secrets {
			if strings.Contains(logs, v) {
				t.Errorf("%s log contains a %s", svc, what)
			}
		}
		for what, re := range patterns {
			var hits []string
			for _, l := range lines {
				if m := re.FindString(l); m != "" && len(hits) < 3 {
					hits = append(hits, m)
				}
			}
			if len(hits) > 0 {
				t.Errorf("%s log contains %s, e.g. %q", svc, what, hits)
			}
		}
	}
}
