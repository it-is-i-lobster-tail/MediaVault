//go:build neptone_system

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

func init() { register(1, "bootstrap", parallel, s01Bootstrap) }

var qrRE = regexp.MustCompile(`^neptone://enroll\?v=1&n=([A-Za-z0-9.-]+)&e=([A-Za-z0-9.:-]+)&a=([A-Za-z0-9.:-]+)&ca=([A-Za-z0-9_-]{43})&c=([a-z2-7]{34})&x=([0-9]+)$`)

func s01Bootstrap(h *harness.H) {
	t := h.T

	h.Step("the bootstrap operator authenticates and is an operator")
	me := h.Op.Get(t, "/v1/me").Want(200).M()
	if me.S("role") != "operator" || me.S("account.id") != "operator" {
		t.Fatalf("operator /v1/me: role %q account %q", me.S("role"), me.S("account.id"))
	}
	accts := h.Op.Get(t, "/v1/admin/accounts").Want(200).M()
	var opAcct harness.M
	for _, a := range accts.Ms("accounts") {
		if a.S("id") == "operator" {
			opAcct = a
		}
	}
	if opAcct == nil || opAcct.S("role") != "operator" {
		t.Fatalf("bootstrap account missing or not an operator: %v", accts)
	}
	if len(opAcct.L("libraries")) != 0 {
		t.Errorf("the bootstrap account must have no library grant, has %v", opAcct.L("libraries"))
	}

	h.Step("init against the live state volume refuses and changes nothing")
	// (S17 repeats this with the API stopped, where init must refuse the
	// existing database itself rather than the held lock.)
	out, err := h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "api-init")
	h.WriteArtifact("api-init-again.log", []byte(out))
	if err == nil {
		t.Errorf("neptone-api init succeeded on an existing database:\n%s", out)
	}
	h.Op.Get(t, "/v1/admin/status").Want(200)
	if me2 := h.Op.Get(t, "/v1/me").Want(200).M(); me2.S("account.id") != "operator" {
		t.Errorf("operator identity changed after a refused init: %v", me2)
	}

	h.Step("create a listener account (server-generated id) and one with a chosen id")
	gen := h.Op.Post(t, "/v1/admin/accounts", map[string]any{"display_name": "Generated Id"}).Want(201).M()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(gen.S("account.id")) || gen.S("account.role") != "listener" || gen.S("audit_id") == "" {
		t.Errorf("generated account: %v", gen)
	}
	acct := harness.Unique("s01")
	h.Op.Post(t, "/v1/admin/accounts", map[string]any{"id": acct, "display_name": "Bootstrap Listener"}).Want(201)
	h.Op.Post(t, "/v1/admin/accounts", map[string]any{"id": acct, "display_name": "again"}).WantProblem(409, "account_exists")

	h.Step("a new account has no grants until granted explicitly")
	a := h.Op.Get(t, "/v1/admin/accounts/"+acct).Want(200).M()
	if len(a.L("account.libraries")) != 0 {
		t.Errorf("new account has libraries %v", a.L("account.libraries"))
	}
	h.Grant(t, acct, "books-main", "podcasts")
	a = h.Op.Get(t, "/v1/admin/accounts/"+acct).Want(200).M()
	if got := strs(a.L("account.libraries")); !slices.Equal(sorted(got), []string{"books-main", "podcasts"}) {
		t.Errorf("granted libraries %v", got)
	}

	h.Step("enrollment code: QR payload text, canonical, pinned to the server root")
	label := harness.Unique("s01-phone")
	en := h.NewEnrollment(t, acct, label)
	m := qrRE.FindStringSubmatch(en.QRPayload)
	if m == nil {
		t.Fatalf("QR payload is not canonical v1: %q", en.QRPayload)
	}
	rootSum := sha256.Sum256(h.ServerRoot().Raw)
	wantCA := base64.RawURLEncoding.EncodeToString(rootSum[:])
	wantE, wantA := fmt.Sprintf("localhost:%d", h.Env.EnrollPort), fmt.Sprintf("localhost:%d", h.Env.APIPort)
	if m[1] != h.Env.ServerName || m[2] != wantE || m[3] != wantA || m[4] != wantCA || m[5] != en.Code || m[6] != fmt.Sprint(en.ExpiresAt) {
		t.Errorf("QR fields %v; want n=%s e=%s a=%s ca=%s c=%s x=%d", m[1:], h.Env.ServerName, wantE, wantA, wantCA, en.Code, en.ExpiresAt)
	}
	if en.QR.Code != en.Code || en.QR.ServerCASHA256 == "" || en.QR.EnrollAddress != wantE || en.QR.APIAddress != wantA || en.DeviceURI != "urn:neptone:device:"+label {
		t.Errorf("enrollment response: %+v", en)
	}
	if left := en.ExpiresAt - time.Now().Unix(); left < 30 || left > 3600 {
		t.Errorf("code lifetime %d s outside the configured TTL", left)
	}
	if _, e := enroll.ParseQR(en.QRPayload); e != nil {
		t.Errorf("strict QR parser refuses the server's payload: %v", e)
	}
	list := h.Op.Get(t, "/v1/admin/enrollments?account_id="+acct).Want(200)
	if strings.Contains(string(list.Body), en.Code) || strings.Contains(string(list.Body), en.Code[8:]) {
		t.Errorf("enrollment list reveals the code")
	}
	if st := list.M().S("enrollments.0.state"); st != "pending" {
		t.Errorf("enrollment state %q, want pending", st)
	}

	h.Step("redeem with a fresh key; a replay with the same key gets the same certificate")
	q, _ := enroll.ParseQR(en.QRPayload)
	dev := h.Redeem(t, en.QRPayload, label)
	replay, _ := h.RedeemRaw(t, q, q.Code, dev.Key)
	if replay.Want(200).M().S("certificate_chain_pem") != dev.ChainPEM {
		t.Errorf("replayed redemption returned a different certificate chain")
	}
	if st := h.Op.Get(t, "/v1/admin/enrollments?account_id="+acct).Want(200).M().S("enrollments.0.state"); st != "redeemed" {
		t.Errorf("enrollment state after redeem %q", st)
	}

	h.Step("/v1/me as the new device")
	me = dev.Get(t, "/v1/me").Want(200).M()
	if me.S("role") != "listener" || me.S("account.id") != acct || me.S("device.uri") != dev.URI || me.S("device.source") != "enrollment" || me.S("device.id") != dev.ID {
		t.Errorf("/v1/me identity: %v", me)
	}
	kinds := map[string][]string{}
	for _, g := range me.Ms("grants") {
		kinds[g.S("library_id")] = strs(g.L("media_kinds"))
	}
	if len(kinds) != 2 || !slices.Equal(kinds["books-main"], []string{"audiobook"}) || !slices.Equal(kinds["podcasts"], []string{"podcast"}) {
		t.Errorf("/v1/me grants %v, want books-main:[audiobook] podcasts:[podcast]", kinds)
	}
	if me.Has("offline_policy") || !me.B("certificate.renewal_available") || me.N("certificate.not_after") != float64(dev.NotAfter) {
		t.Errorf("/v1/me offline_policy (removed: downloads stay playable offline) or certificate: %v %v", me.O("offline_policy"), me.O("certificate"))
	}
	if me.N("limits.requests_per_minute") != 600 || me.N("limits.streams_per_device") != 4 || me.N("limits.max_request_body_bytes") != 16384 {
		t.Errorf("/v1/me limits: %v", me.O("limits"))
	}
	feats := strs(me.L("features"))
	for _, f := range []string{"audiobook", "podcast", "music", "enrollment", "certificate_renewal"} {
		if !slices.Contains(feats, f) {
			t.Errorf("/v1/me features %v lack %q", feats, f)
		}
	}
	dev.Get(t, "/v1/admin/accounts").WantProblem(403, "operator_required")

	h.Step("the operator sees the device and the audit trail")
	devs := h.Op.Get(t, "/v1/admin/devices?account_id="+acct).Want(200).M()
	if len(devs.Ms("devices")) != 1 || devs.S("devices.0.source") != "enrollment" || !devs.B("devices.0.active") {
		t.Errorf("admin devices: %v", devs)
	}
	ops := auditOps(h, t, 500)
	for _, want := range []string{"account-created", "enrollment-created", "enrollment-redeemed"} {
		if !ops[want] {
			t.Errorf("audit lacks %q (have %v)", want, keys(ops))
		}
	}
}
