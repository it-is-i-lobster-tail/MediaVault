//go:build neptone_system

package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(20, "collector_safety", parallel, s20CollectorSafety) }

func s20CollectorSafety(h *harness.H) {
	t := h.T
	tag := harness.Unique("s20")
	feedIP := h.FeedhostIP()

	h.Step("the collector container is isolated: read-only, no capabilities, only its own volumes")
	cfgOut, err := h.Compose(ctxTimeout(time.Minute), "--profile", "tools", "config", "--format", "json", "podcast-collector")
	if err != nil {
		t.Fatalf("compose config: %v\n%s", err, cfgOut)
	}
	var cfg struct {
		Services map[string]struct {
			ReadOnly    bool     `json:"read_only"`
			CapDrop     []string `json:"cap_drop"`
			SecurityOpt []string `json:"security_opt"`
			User        string   `json:"user"`
			Volumes     []struct {
				Type, Source, Target string
				ReadOnly             bool `json:"read_only"`
			} `json:"volumes"`
		} `json:"services"`
	}
	if e := json.Unmarshal([]byte(cfgOut[strings.Index(cfgOut, "{"):]), &cfg); e != nil {
		t.Fatalf("compose config json: %v", e)
	}
	svc := cfg.Services["podcast-collector"]
	if !svc.ReadOnly || !slices.Equal(svc.CapDrop, []string{"ALL"}) || !slices.Contains(svc.SecurityOpt, "no-new-privileges:true") || svc.User != "65532:65532" {
		t.Errorf("collector hardening: %+v", svc)
	}
	for _, v := range svc.Volumes {
		switch v.Target {
		case "/requests", "/config":
			if !v.ReadOnly {
				t.Errorf("collector mounts %s writable", v.Target)
			}
		case "/staging", "/collector-state":
		default:
			t.Errorf("collector mounts an unexpected path %s (%s)", v.Target, v.Source)
		}
		for _, bad := range []string{"state", "pki", "tls", "bootstrap", "backup", "podcast-store", "podcast-reports"} {
			if v.Type == "volume" && v.Source == bad {
				t.Errorf("collector mounts the %s volume", bad)
			}
		}
	}

	origin := func(id string, mod map[string]any) map[string]any {
		o := h.StrictOrigin(id, 8443, "/hostile/")
		for k, v := range mod {
			o[k] = v
		}
		return o
	}
	pub := func(id, feed string, ports ...int) map[string]any {
		s := map[string]any{"id": id, "mode": "public", "feed": feed}
		if len(ports) > 0 {
			s["allow_ports"] = ports
		}
		return s
	}

	h.Step("registry validation refuses unsafe sources and origins before any request")
	refusals := []struct {
		name, want string
		reg        harness.Registry
	}{
		{"http feed", "public_https_required", harness.Registry{Sources: []map[string]any{pub("ssrf-http", "http://feeds.systest-public.net/feed.xml")}}},
		{"IPv4 literal", "public_ip_literal_forbidden", harness.Registry{Sources: []map[string]any{pub("ssrf-ip", "https://"+feedIP+"/feed.xml")}}},
		{"IPv6 literal", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-ip6", "https://[::1]/feed.xml")}}},
		{"numeric host 127.1", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-num", "https://127.1/feed.xml")}}},
		{"hex host", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-hex", "https://0x7f.0.0.1/feed.xml")}}},
		{"localhost", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-localhost", "https://localhost/feed.xml")}}},
		{"internal name", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-internal", "https://metadata.google.internal/feed.xml")}}},
		{"single label", "public_host_invalid", harness.Registry{Sources: []map[string]any{pub("ssrf-label", "https://api/feed.xml")}}},
		{"unlisted port", "public_port_forbidden", harness.Registry{Sources: []map[string]any{pub("ssrf-port", "https://feeds.systest-public.net:8444/feed.xml")}}},
		{"service port in allow_ports", "invalid_public_port", harness.Registry{Sources: []map[string]any{pub("ssrf-redis", "https://feeds.systest-public.net:6379/feed.xml", 6379)}}},
		{"low port in allow_ports", "invalid_public_port", harness.Registry{Sources: []map[string]any{pub("ssrf-low", "https://feeds.systest-public.net:80/feed.xml", 80)}}},
		{"userinfo", "public_userinfo_forbidden", harness.Registry{Sources: []map[string]any{pub("ssrf-user", "https://user:secret@feeds.systest-public.net/feed.xml")}}},
		{"origin fields on a public source", "invalid_public_source", harness.Registry{Sources: []map[string]any{{"id": "ssrf-mixed", "mode": "public", "feed": "https://feeds.systest-public.net/feed.xml", "feed_origin": "x"}}}},
		{"unknown registry field", "invalid_collector_registry", harness.Registry{Sources: []map[string]any{{"id": "ssrf-unknown", "mode": "public", "feed": "https://feeds.systest-public.net/feed.xml", "allow_private": true}}}},
		{"loopback origin IP", "invalid_origin_ip", harness.Registry{Origins: []map[string]any{origin("o-loop", map[string]any{"ips": []string{"127.0.0.1"}})}, Sources: []map[string]any{{"id": "ssrf-o1", "feed": "https://" + harness.FeedHost + ":8443/hostile/x.xml", "feed_origin": "o-loop"}}}},
		{"metadata origin IP", "invalid_origin_ip", harness.Registry{Origins: []map[string]any{origin("o-meta", map[string]any{"ips": []string{"169.254.169.254"}})}, Sources: []map[string]any{{"id": "ssrf-o2", "feed": "https://" + harness.FeedHost + ":8443/hostile/x.xml", "feed_origin": "o-meta"}}}},
		{"private origin IP without allow_private", "invalid_origin_ip", harness.Registry{Origins: []map[string]any{origin("o-priv", map[string]any{"allow_private": false})}, Sources: []map[string]any{{"id": "ssrf-o3", "feed": "https://" + harness.FeedHost + ":8443/hostile/x.xml", "feed_origin": "o-priv"}}}},
		{"unqualified origin", "origin_not_qualified", harness.Registry{Origins: []map[string]any{origin("o-future", map[string]any{"qualified_at": time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)})}, Sources: []map[string]any{{"id": "ssrf-o4", "feed": "https://" + harness.FeedHost + ":8443/hostile/x.xml", "feed_origin": "o-future"}}}},
		{"IP-literal origin host", "invalid_origin", harness.Registry{Origins: []map[string]any{origin("o-iphost", map[string]any{"host": feedIP})}, Sources: []map[string]any{{"id": "ssrf-o5", "feed": "https://" + feedIP + ":8443/hostile/x.xml", "feed_origin": "o-iphost"}}}},
		{"feed outside the origin prefixes", "invalid_feed_registration", harness.Registry{Origins: []map[string]any{origin("o-prefix", nil)}, Sources: []map[string]any{{"id": "ssrf-o6", "feed": "https://" + harness.FeedHost + ":8443/systest-base/feed.xml", "feed_origin": "o-prefix"}}}},
		{"relative credential path", "invalid_credential_path", harness.Registry{Origins: []map[string]any{origin("o-cred", map[string]any{"key": "creds/collector-key.pem"})}, Sources: []map[string]any{{"id": "ssrf-o7", "feed": "https://" + harness.FeedHost + ":8443/hostile/x.xml", "feed_origin": "o-cred"}}}},
	}
	for _, c := range refusals {
		c.reg.SkipIndexer = true
		res := h.Collect(c.reg)
		if res.ExitCode == 0 || !strings.Contains(res.Output, c.want) {
			t.Errorf("%s: want refusal %q, got exit %d:\n%s", c.name, c.want, res.ExitCode, harness.Tail(res.Output, 5))
		}
		if a := h.FeedAcceptsDuring(res); len(a) != 0 {
			t.Errorf("%s: the refused registry still connected to feedhost: %v", c.name, a)
		}
	}

	h.Step("public mode never connects to loopback, private, link-local, metadata, CGNAT or ULA addresses")
	targets := map[string]string{
		"ssrf-loopback":  "https://loopback.systest-public.net/feed.xml",
		"ssrf-metadata":  "https://metadata.systest-public.net/latest/meta-data/",
		"ssrf-private10": "https://private10.systest-public.net/feed.xml",
		"ssrf-cgnat":     "https://cgnat.systest-public.net/feed.xml",
		"ssrf-v6loop":    "https://v6loop.systest-public.net/feed.xml",
		"ssrf-ula":       "https://ula.systest-public.net/feed.xml",
		"ssrf-rebind":    "https://rebind.systest-public.net/feed.xml",
		"ssrf-docker":    "https://feeds.systest-public.net:8444/feed.xml", // feedhost's own private address, classical listener
	}
	var srcs []map[string]any
	for _, id := range sortedKeys(targets) {
		if id == "ssrf-docker" {
			srcs = append(srcs, pub(id, targets[id], 8444))
		} else {
			srcs = append(srcs, pub(id, targets[id]))
		}
	}
	res := h.Collect(harness.Registry{Sources: srcs, SkipIndexer: true})
	if res.ExitCode == 0 {
		t.Errorf("collector reported success for forbidden-only sources:\n%s", res.Output)
	}
	for id := range targets {
		f := res.Fetches(id)
		if len(f) != 1 || f[0].N("status") != 0 || f[0].S("error") != "source_unavailable" || f[0].S("tls_version") != "" {
			t.Errorf("%s: run report %v, want one refused feed attempt without a response", id, f)
		}
		if cp := h.Checkpoint(id); cp == nil || cp.N("next") <= float64(time.Now().Unix()) || cp.S("title") != "" {
			t.Errorf("%s: checkpoint %v, want a backed-off source with no feed", id, cp)
		}
	}
	if a := h.FeedAcceptsDuring(res); len(a) != 0 {
		t.Errorf("public mode connected to a private address: %v", a)
	}

	h.Step("a strict origin refuses hostile feeds, redirects, status codes and slow publishers")
	pfx := "/hostile/" + tag + "/"
	u := func(n string) string { return "https://" + harness.FeedHost + ":8443" + pfx + n }
	items := make([]harness.FeedItem, 2001)
	for i := range items {
		items[i] = harness.FeedItem{GUID: fmt.Sprintf("%s-%d", tag, i), Title: fmt.Sprintf("Item %d", i)}
	}
	h.PutFeedFile("hostile/"+tag+"/items.xml", harness.RSS("Too Many", "", items))
	h.PutFeedFile("hostile/"+tag+"/utf8.xml", []byte("<?xml version=\"1.0\"?><rss version=\"2.0\"><channel><title>bad \xff\xfe bytes</title></channel></rss>"))
	laughs := `<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lol"><!ENTITY lol2 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;"><!ENTITY lol3 "&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;">]><rss version="2.0"><channel><title>&lol3;</title></channel></rss>`
	xxe := `<?xml version="1.0"?><!DOCTYPE r [<!ENTITY x SYSTEM "file:///etc/passwd">]><rss version="2.0"><channel><title>&x;</title></channel></rss>`
	blockedFeed := harness.RSS("Hostile 1", "", []harness.FeedItem{
		{GUID: tag + "-elsewhere", Title: tag + " elsewhere", Published: time.Now().Add(-time.Hour), Enclosure: "https://cdn.elsewhere.test/audio.mp3"},
		{GUID: tag + "-plain", Title: tag + " plain http", Published: time.Now().Add(-2 * time.Hour), Enclosure: "http://" + harness.FeedHost + pfx + "a.mp3"},
	})
	h.PutFeedFile("hostile/"+tag+"/blocked.xml", blockedFeed)
	routes := map[string]harness.FeedRoute{
		pfx + "blocked.xml":  {File: "hostile/" + tag + "/blocked.xml", Type: "application/rss+xml"},
		pfx + "laughs.xml":   {Body: laughs, Type: "application/rss+xml"},
		pfx + "xxe.xml":      {Body: xxe, Type: "application/rss+xml"},
		pfx + "items.xml":    {File: "hostile/" + tag + "/items.xml", Type: "application/rss+xml"},
		pfx + "big.xml":      {Body: `<?xml version="1.0"?><rss version="2.0"><channel><title>big</title>`, PadBytes: 4<<20 + 1<<16, Type: "application/rss+xml"},
		pfx + "utf8.xml":     {File: "hostile/" + tag + "/utf8.xml", Type: "application/rss+xml"},
		pfx + "redirect.xml": {Status: 302, Redirect: u("target.xml")},
		pfx + "target.xml":   {File: "hostile/" + tag + "/blocked.xml", Type: "application/rss+xml"},
		pfx + "gone.xml":     {Status: 410},
		pfx + "slow.xml":     {HeaderDelayMS: 21000, File: "hostile/" + tag + "/blocked.xml"},
		pfx + "gzip.xml":     {File: "hostile/" + tag + "/blocked.xml", Headers: map[string]string{"Content-Encoding": "gzip"}},
		pfx + "html.xml":     {Body: "<html><body>not a feed</body></html>", Type: "text/html"},
		pfx + "backoff.xml":  {Status: 429, Headers: map[string]string{"Retry-After": "3600"}},
	}
	if h.Env.Full {
		routes[pfx+"idle.xml"] = harness.FeedRoute{Body: strings.Repeat("<!-- x -->", 4), Chunk: 10, BodyDelayMS: 31000}
		routes[pfx+"total.xml"] = harness.FeedRoute{Body: strings.Repeat("<!-- x -->", 6), Chunk: 10, BodyDelayMS: 19000}
	}
	h.SetFeedRoutes(routes)
	strictCases := []struct{ id, file, want string }{
		{"systest-h1", "blocked.xml", ""}, // parses; both enclosures are off-origin
		{"systest-h2", "laughs.xml", "xml_directive_forbidden"},
		{"systest-h3", "items.xml", "too_many_items"},
		{"systest-h4", "big.xml", "input_too_large"},
		{"systest-h5", "utf8.xml", "invalid_utf8"},
		{"systest-h6", "redirect.xml", "redirect_needs_review"},
		{"systest-h7", "gone.xml", "source_removed"},
		{"systest-h8", "slow.xml", "source_unavailable"},
		{"hostile-xxe", "xxe.xml", "xml_directive_forbidden"},
		{"hostile-gzip", "gzip.xml", "content_encoding_unsupported"},
		{"hostile-html", "html.xml", "rss_2_required"},
		{"hostile-backoff", "backoff.xml", "source_backoff"},
	}
	if h.Env.Full {
		strictCases = append(strictCases, struct{ id, file, want string }{"hostile-idle", "idle.xml", ""}, struct{ id, file, want string }{"hostile-total", "total.xml", ""})
	}
	reg := harness.Registry{Origins: []map[string]any{
		h.StrictOrigin("feedhost-hostile", 8443, "/hostile/"),
		origin("feedhost-classical", map[string]any{"port": 8444}),
	}}
	for _, c := range strictCases {
		reg.Sources = append(reg.Sources, map[string]any{"id": c.id, "feed": u(c.file), "feed_origin": "feedhost-hostile", "media_origins": []string{"feedhost-hostile"}})
	}
	reg.Sources = append(reg.Sources, map[string]any{"id": "hostile-classical", "feed": "https://" + harness.FeedHost + ":8444" + pfx + "blocked.xml", "feed_origin": "feedhost-classical"})
	start := time.Now()
	res = h.Collect(reg)
	for _, c := range strictCases {
		if c.want != "" && !strings.Contains(res.Output, c.id+": "+c.want) {
			t.Errorf("%s (%s): want %q in the collector result:\n%s", c.id, c.file, c.want, harness.Tail(res.Output, 20))
		}
		if c.want == "" && c.id != "systest-h1" && !strings.Contains(res.Output, c.id+": ") {
			t.Errorf("%s: slow publisher was not refused:\n%s", c.id, harness.Tail(res.Output, 20))
		}
	}
	if strings.Contains(res.Output, "systest-h1: ") {
		t.Errorf("a feed with off-origin enclosures failed instead of marking them blocked:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "hostile-classical: source_unavailable") {
		t.Errorf("strict mode did not refuse a classical (ECDSA) publisher:\n%s", harness.Tail(res.Output, 20))
	}
	var sawClassicalAccept bool
	for _, a := range h.FeedAcceptsDuring(res) {
		sawClassicalAccept = sawClassicalAccept || a.Listener == "classical"
	}
	for _, rq := range h.FeedRequests(start, pfx) {
		if rq.Listener == "classical" {
			t.Errorf("strict mode sent an HTTP request to a classical publisher: %+v", rq)
		}
		if rq.Path == pfx+"target.xml" {
			t.Errorf("strict mode followed a redirect")
		}
		if strings.HasSuffix(rq.Path, "a.mp3") {
			t.Errorf("strict mode fetched an off-origin enclosure: %+v", rq)
		}
	}
	if !sawClassicalAccept {
		t.Errorf("the classical publisher never saw the connection attempt (test setup)")
	}
	for _, id := range []string{"systest-h6", "systest-h7"} {
		if cp := h.Checkpoint(id); cp == nil || !cp.B("paused") {
			t.Errorf("%s: checkpoint %v, want paused for review", id, cp)
		}
	}
	if cp := h.Checkpoint("hostile-backoff"); cp == nil || cp.N("next") < float64(time.Now().Add(55*time.Minute).Unix()) {
		t.Errorf("Retry-After not honoured: checkpoint %v", cp)
	}
	for _, id := range []string{"systest-h2", "systest-h3", "systest-h4", "systest-h5", "hostile-xxe"} {
		if cp := h.Checkpoint(id); cp != nil && cp.S("title") != "" {
			t.Errorf("%s: a refused feed reached the checkpoint: %v", id, cp)
		}
	}

	h.Step("off-origin enclosures surface as blocked episodes, never fetched")
	_, dev := h.Listener(t, "s20", "podcasts")
	var blocked []harness.M
	harness.Eventually(t, 150*time.Second, "import of the blocked-media batch", func() bool {
		blocked = nil
		for _, s := range pages(t, dev.Client, "/v1/shows?q=Hostile%201", "shows") {
			for _, e := range pages(t, dev.Client, "/v1/shows/"+s.S("id")+"/episodes", "episodes") {
				if strings.HasPrefix(e.S("title"), tag+" ") {
					blocked = append(blocked, e)
				}
			}
		}
		return len(blocked) == 2
	})
	for _, e := range blocked {
		if e.S("availability") != "blocked" || e.S("recovery_action") != "ask_operator_to_review_source" {
			t.Errorf("off-origin episode %v", e)
		}
		dev.Get(t, "/v1/episodes/"+e.S("id")+"/audio").WantProblem(409, "episode_audio_unavailable")
	}
	for _, s := range h.Op.Get(t, "/v1/admin/podcast-sources").Want(200).M().Ms("sources") {
		if s.S("source_id") == "systest-h1" && s.N("blocked_episodes") < 2 {
			t.Errorf("source status %v: want the blocked episodes counted", s)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string { return keys(m) }
