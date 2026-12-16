//go:build neptone_system

package e2e

import (
	"crypto/mldsa"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

func init() { register(10, "revocation", parallel, s10Revocation) }

func metricCounter(h *harness.H, name string) float64 {
	return h.Op.Get(h.T, "/v1/admin/metrics").Want(200).M().N("counters." + name)
}

// s10Revocation: revoking one device mid-playback and mid-download ends
// its access at once and deletes its downloads; the account's other
// device carries on.
func s10Revocation(h *harness.H) {
	t := h.T
	acct := h.CreateAccount(t, "s10", "music-main", "books-main", "lab-long")
	label := harness.Unique("s10-phone")
	en := h.NewEnrollment(t, acct, label)
	phone := h.Redeem(t, en.QRPayload, label)
	tablet := h.Enroll(t, acct, harness.Unique("s10-tablet"))

	h.Step("both devices download: the phone an album (original) and a book (transcoded), the tablet a track")
	matrix := largestTrack(t, phone.Client, "music-main")
	albumID := matrix.S("album.id")
	books := pages(t, phone.Client, "/v1/books", "books")
	dl := phone.Post(t, "/v1/me/downloads", map[string]any{"items": []map[string]any{
		{"kind": "album", "id": albumID, "profile": "original"},
		{"kind": "book", "id": books[0].S("id"), "profile": "24"},
	}}).Want(201).M()
	albumDL, bookDL := dl.S("downloads.0.id"), dl.S("downloads.1.id")
	var file string
	harness.Eventually(t, 60*time.Second, "album download ready", func() bool {
		m := phone.Get(t, "/v1/me/downloads/"+albumDL, harness.Quiet()).Want(200).M()
		if m.S("state") == "ready" {
			file = m.S("files.0.url")
			return true
		}
		return false
	})
	phone.Get(t, file, harness.Range("bytes=0-99")).Want(206)
	tdl := tablet.Post(t, "/v1/me/downloads", map[string]any{"items": []map[string]any{{"kind": "music_track", "id": matrix.S("id"), "profile": "original"}}}).Want(201).M()
	tabletDL := tdl.S("downloads.0.id")
	before := metricCounter(h, "download_files_revoked")

	h.Step("revoke the phone while it is streaming")
	// A short compressed file can already be in socket buffers before the
	// revoke arrives. Both fixture sets provide this large uncompressed WAV.
	var path string
	for _, tr := range pages(t, phone.Client, "/v1/music/tracks?library=lab-long", "tracks") {
		if tr.S("title") == "Long Tone 4" {
			path = "/v1/music/tracks/" + tr.S("id") + "/audio"
		}
	}
	if path == "" {
		t.Fatal("missing lab-long WAV fixture")
	}
	var revoked time.Time
	cut, total, got := streamCut(t, phone.Client, path, func() {
		h.Revoke(t, phone.ID)
		revoked = time.Now()
	})
	elapsed := time.Since(revoked)
	h.Logf("stream during revocation: %d of %d bytes, cut=%v, drain after acknowledgement=%s", got, total, cut, elapsed)
	if total <= 8<<20 || got < 1024 || got >= total || !cut || elapsed >= 10*time.Second {
		t.Errorf("expected a partial stream ending promptly after revocation, received %d/%d, drain=%s", got, total, elapsed)
	}
	phone.Get(t, path, harness.Range("bytes=0-99")).WantProblem(403, "device_denied")

	h.Step("the phone is refused everywhere, on its open connection and on new ones")
	phone.Get(t, "/v1/me").WantProblem(403, "device_denied")
	phone.Get(t, "/v1/music/tracks/"+matrix.S("id")+"/audio", harness.Range("bytes=0-99")).WantProblem(403, "device_denied")
	phone.Get(t, file, harness.Range("bytes=100-199")).WantProblem(403, "device_denied")
	phone.Post(t, "/v1/me/downloads", map[string]any{"items": []map[string]any{{"kind": "album", "id": albumID, "profile": "original"}}}).WantProblem(403, "device_denied")
	phone.Close()
	fresh := h.DeviceClient("phone-new-conn", phone.Cert)
	defer fresh.Close()
	fresh.Get(t, "/v1/me").WantProblem(403, "device_denied")
	der, _ := enroll.BuildCSR(mustKey(t), "")
	fresh.Post(t, "/v1/me/certificate", map[string]any{"csr_pem": enroll.EncodeCSR(der)}).WantProblem(403, "device_denied")

	h.Step("the phone's downloads are gone; the tablet's remain")
	for _, d := range pages(t, h.Op, "/v1/admin/downloads?account="+acct, "downloads") {
		if d.S("device_id") == phone.ID {
			t.Errorf("revoked device still holds download %s (%s)", d.S("id"), d.S("state"))
		}
	}
	if after := metricCounter(h, "download_files_revoked"); after <= before {
		t.Errorf("download_files_revoked did not move (%v -> %v)", before, after)
	}
	_ = bookDL
	tablet.Get(t, "/v1/me").Want(200)
	tablet.Get(t, "/v1/me/downloads/"+tabletDL).Want(200)
	tablet.Get(t, "/v1/music/tracks/"+matrix.S("id")+"/audio", harness.Range("bytes=0-99")).Want(206)
	for _, d := range pages(t, tablet.Client, "/v1/me/downloads?device=all", "downloads") {
		if d.S("id") == albumDL || d.S("id") == bookDL {
			t.Errorf("the tablet still lists the revoked phone's download %s", d.S("id"))
		}
	}

	h.Step("the operator view: inactive device, audit entry, label reusable")
	devs := h.Op.Get(t, "/v1/admin/devices?account_id="+acct).Want(200).M().Ms("devices")
	for _, d := range devs {
		if d.S("id") == phone.ID && d.B("active") {
			t.Errorf("revoked device still active: %v", d)
		}
	}
	found := false
	for _, e := range auditEntries(h, t, "revoke", 200) {
		if e.S("operation") == "revoke" && e.S("target") != "" && containsAny(e.S("target"), phone.ID, phone.URI) {
			found = true
		}
	}
	if !found {
		t.Errorf("no revoke audit entry for %s", phone.ID)
	}
	q, _ := enroll.ParseQR(en.QRPayload)
	replay, _ := h.RedeemRaw(t, q, q.Code, phone.Key)
	replay.WantProblem(403, "enrollment_refused")
	again := h.Enroll(t, acct, label)
	again.Get(t, "/v1/me").Want(200)
	if again.ID == phone.ID {
		t.Errorf("re-enrolled label reuses the revoked device id")
	}
}

func mustKey(t interface{ Fatal(...any) }) *mldsa.PrivateKey {
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		t.Fatal(e)
	}
	return k
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if x != "" && indexOf(s, x) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
