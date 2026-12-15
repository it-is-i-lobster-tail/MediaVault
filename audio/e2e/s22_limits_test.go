//go:build neptone_system

package e2e

import (
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func init() { register(22, "limits", serial, s22Limits) }

// s22Open opens a stream and leaves the body unread.
func s22Open(t interface{ Helper() }, h *harness.H, d *harness.Device, path string) *harness.Resp {
	return d.Get(h.T, path, harness.Stream(), harness.Timeout(2*time.Minute))
}

func s22CloseAll(rs []*harness.Resp) {
	for _, r := range rs {
		if r != nil && r.Stream != nil {
			r.Stream.Close()
		}
	}
}

func s22RetryAfter(h *harness.H, r *harness.Resp, max int) {
	h.T.Helper()
	ra, e := strconv.Atoi(r.Header.Get("Retry-After"))
	if e != nil || ra < 1 || ra > max {
		h.T.Errorf("%s %s -> %d %s: Retry-After %q, want 1..%d", r.Method, r.Path, r.Status, r.Code(), r.Header.Get("Retry-After"), max)
	}
}

// s22Limits: every documented limit answers with its problem code (and
// Retry-After where documented) and the service stays healthy.
func s22Limits(h *harness.H) {
	t := h.T
	acct, dev := h.Listener(t, "s22", "lab-long", "music-main")
	long := pages(t, dev.Client, "/v1/music/tracks?library=lab-long", "tracks")
	if len(long) < 3 {
		t.Fatalf("lab-long has %d tracks", len(long))
	}
	// Unread streams hold their slot only if the file is much larger than the
	// socket and port-proxy buffers: use the 85 MB WAV for held streams and
	// the FLAC tones for live transcodes.
	var wav string
	var flacs []string
	for _, tr := range long {
		if tr.S("title") == "Long Tone 4" {
			wav = "/v1/music/tracks/" + tr.S("id") + "/audio"
		} else {
			flacs = append(flacs, "/v1/music/tracks/"+tr.S("id")+"/audio")
		}
	}
	if wav == "" || len(flacs) == 0 {
		t.Fatalf("lab-long lacks the WAV or FLAC tones: %v", long)
	}
	audio := func(i int) string { return wav }
	flac := func(i int) string { return flacs[i%len(flacs)] }
	panics0 := metricCounter(h, "handler_panics")

	h.Step("request size: body over 16 KiB, query over 2048 bytes, path over 400 bytes")
	big := strings.Repeat("x", 17<<10)
	r := dev.Post(t, "/v1/me/playlists", map[string]any{"name": "s22", "description": big}, harness.Invalid())
	if r.Status != 400 && r.Status != 413 {
		t.Errorf("17 KiB body: %d %s, want 400/413", r.Status, r.Code())
	}
	// 2048 bytes on most routes; GET /music/tracks takes 4096 (ids= with 100 ids).
	dev.Get(t, "/v1/albums?q="+strings.Repeat("a", 2100), harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Get(t, "/v1/music/tracks?q="+strings.Repeat("a", 4200), harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Get(t, "/v1/music/tracks/"+strings.Repeat("a", 420), harness.Invalid()).WantProblem(400, "invalid_request")

	h.Step("streams: 4 per device, the fifth is 429 stream_limit")
	var open []*harness.Resp
	for i := 0; i < 4; i++ {
		open = append(open, s22Open(t, h, dev, audio(i)).Want(200))
	}
	if st := h.Op.Get(t, "/v1/admin/status").Want(200).M(); st.N("active_streams") < 4 {
		t.Errorf("active_streams %v with 4 open streams", st.N("active_streams"))
	}
	fifth := dev.Get(t, audio(4), harness.Range("bytes=0-99"))
	if !fifth.IsProblem(429, "stream_limit") {
		t.Errorf("fifth stream: %d %s, want 429 stream_limit (the earlier streams may have drained into buffers)", fifth.Status, fifth.Code())
	} else if fifth.Header.Get("Retry-After") != "" {
		s22RetryAfter(h, fifth, 60)
	}
	other := h.Enroll(t, acct, harness.Unique("s22-tablet"))
	other.Get(t, audio(0), harness.Range("bytes=0-99")).Want(206)
	open[0].Stream.Close()
	harness.Eventually(t, 10*time.Second, "a slot frees after closing a stream", func() bool {
		return dev.Get(t, audio(1), harness.Range("bytes=0-99"), harness.Quiet()).Status == 206
	})
	s22CloseAll(open)

	h.Step("streams: 64 in total across devices, then 429 stream_limit")
	devs := []*harness.Device{dev, other}
	for len(devs) < 17 {
		devs = append(devs, h.Enroll(t, acct, harness.Unique("s22-d")))
	}
	harness.Eventually(t, 20*time.Second, "no active streams left", func() bool {
		return h.Op.Get(t, "/v1/admin/status", harness.Quiet()).M().N("active_streams") == 0
	})
	// Opened 40 ms apart: the listener accepts 32 new connections a second.
	var all []*harness.Resp
	for i := 0; i < 16; i++ {
		for j := 0; j < 4; j++ {
			all = append(all, s22Open(t, h, devs[i], audio(i*4+j)))
			time.Sleep(40 * time.Millisecond)
		}
	}
	ok := 0
	for _, r := range all {
		if r.Status == 200 {
			ok++
		} else {
			t.Errorf("stream %s: %d %s while filling to 64", r.Path, r.Status, r.Code())
		}
	}
	active := h.Op.Get(t, "/v1/admin/status").Want(200).M().N("active_streams")
	h.Logf("%d streams open, active_streams %v", ok, active)
	over := devs[16].Get(t, audio(0), harness.Range("bytes=0-99"))
	if active >= 64 && !over.IsProblem(429, "stream_limit") {
		t.Errorf("65th stream: %d %s, want 429 stream_limit", over.Status, over.Code())
	} else if active < 64 {
		t.Errorf("only %v streams stayed active (want 64): the bodies drained into socket buffers", active)
	}
	s22CloseAll(all)
	harness.Eventually(t, 20*time.Second, "streams released", func() bool {
		return h.Op.Get(t, "/v1/admin/status", harness.Quiet()).M().N("active_streams") == 0
	})

	time.Sleep(1100 * time.Millisecond)
	h.Step("live transcode slots: live_streams = 4, then 429 transcode_limit with Retry-After 5")
	var live []*harness.Resp
	for i := 0; i < 4; i++ {
		d := devs[1+i] // one per device: the per-device stream limit is not the subject
		r := s22Open(t, h, d, fmt.Sprintf("%s?profile=320&t=%d.%03d", flac(i), 1+i, i))
		live = append(live, r)
		if r.Status != 200 || r.Header.Get("X-Neptone-Representation-State") != "streaming" {
			t.Errorf("live stream %d: %d %s state %q", i, r.Status, r.Code(), r.Header.Get("X-Neptone-Representation-State"))
		}
	}
	full := devs[6].Get(t, flac(0)+"?profile=320&t=7.5")
	if full.WantProblem(429, "transcode_limit"); full.Header.Get("Retry-After") != "5" {
		t.Errorf("transcode_limit Retry-After %q, want 5", full.Header.Get("Retry-After"))
	}
	devs[6].Get(t, audio(0), harness.Range("bytes=0-99")).Want(206) // originals still served
	live[0].Stream.Close()
	harness.Eventually(t, 15*time.Second, "a live slot frees after closing", func() bool {
		// A refusal while the slot is still being released is read as a
		// stream (body unread), so this poll is not contract-checked.
		r := devs[7].Get(t, flac(1)+"?profile=320&t=8.25", harness.Stream(), harness.Quiet(), harness.NoContract())
		if r.Stream != nil {
			r.Stream.Close()
		}
		return r.Status == 200
	})
	s22CloseAll(live)

	time.Sleep(1100 * time.Millisecond)
	h.Step("rate limit: 600 requests a minute per device, then 429 request_limit with Retry-After")
	rl := devs[8]
	n, limited := 0, (*harness.Resp)(nil)
	for n < 700 {
		r := rl.Get(t, "/v1/me", harness.Quiet())
		n++
		if r.Status == 429 {
			limited = r
			break
		}
		if r.Status != 200 {
			t.Fatalf("request %d: %d %s", n, r.Status, r.Code())
		}
	}
	if limited == nil {
		t.Errorf("no 429 after %d requests", n)
	} else {
		h.Logf("request_limit after %d requests", n)
		limited.WantProblem(429, "request_limit")
		s22RetryAfter(h, limited, 60)
		if n < 590 || n > 610 {
			t.Errorf("request_limit after %d requests, want about 600", n)
		}
		devs[9].Get(t, "/v1/me").Want(200) // per device
		ra, _ := strconv.Atoi(limited.Header.Get("Retry-After"))
		if ra > 0 && ra <= 60 {
			time.Sleep(time.Duration(ra)*time.Second + 500*time.Millisecond)
			rl.Get(t, "/v1/me").Want(200)
		}
	}

	h.Step("connections: a burst of 80 handshakes is shed by the new-connection rate, not crashed")
	refused0 := metricCounter(h, "connection_refusals")
	cfg := transport.StrictClientConfig(&devs[10].Cert, h.ServerPool(), h.Env.ServerName)
	var good, bad sync.Mutex
	var nGood, nBad int
	var conns []net.Conn
	var cw sync.WaitGroup
	for i := 0; i < 80; i++ {
		cw.Add(1)
		go func() {
			defer cw.Done()
			c, e := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", h.APIAddr(), cfg)
			if e != nil {
				bad.Lock()
				nBad++
				bad.Unlock()
				return
			}
			good.Lock()
			nGood++
			conns = append(conns, c)
			good.Unlock()
		}()
	}
	cw.Wait()
	for _, c := range conns {
		c.Close()
	}
	refused := metricCounter(h, "connection_refusals") - refused0
	h.Logf("burst: %d handshakes completed, %d refused; connection_refusals +%v", nGood, nBad, refused)
	if nBad == 0 || refused == 0 {
		t.Errorf("80 simultaneous handshakes were all accepted (limit 32 new per second)")
	}

	h.Step("healthy afterwards")
	time.Sleep(1100 * time.Millisecond)
	st := h.Op.Get(t, "/v1/admin/status").Want(200).M()
	if st.N("active_streams") != 0 {
		t.Errorf("active_streams %v after closing everything", st.N("active_streams"))
	}
	if p := metricCounter(h, "handler_panics"); p != panics0 {
		t.Errorf("handler_panics %v -> %v", panics0, p)
	}
	dev.Get(t, audio(0), harness.Range("bytes=0-99")).Want(206)
}
