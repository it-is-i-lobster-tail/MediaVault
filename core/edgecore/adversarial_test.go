package edgecore

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// TestConcurrentEnrolOneWins: many enrolments with one code at once; the
// code is consumed in the transaction that sets the credential, so exactly
// one gets a credential and the rest the uniform 401.
func TestConcurrentEnrolOneWins(t *testing.T) {
	e := newLinkEnv(t)
	code := e.addEdge(edgeA)
	const n = 12
	got := make([]answer, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i] = e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": "1.0"})
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	for _, a := range got {
		switch a.status {
		case http.StatusOK:
			won++
		case http.StatusUnauthorized:
			e.problem(a, 401, "invalid_enrolment_code")
		default:
			t.Errorf("enrol answered %d %s", a.status, a.body)
		}
	}
	if won != 1 {
		t.Fatalf("%d enrolments won with one code", won)
	}
}

// TestConcurrentRotationsOneCredential: rotations racing with one
// credential never leave two live credentials. Each stores its answer as
// the pending credential, replacing the one before, so all answer 200 and
// exactly one answered credential is usable; the others are refused
// without revoking the edge, and the old credential stays current until
// the usable one is first used.
func TestConcurrentRotationsOneCredential(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	const n = 10
	got := make([]answer, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i] = e.do("POST", "/edge/v1/credential", r.Credential, nil)
		}()
	}
	close(start)
	wg.Wait()
	usable := 0
	for _, a := range got {
		if a.status != http.StatusOK {
			t.Fatalf("rotation answered %d %s", a.status, a.body)
		}
		var c struct{ Credential string }
		if err := json.Unmarshal(a.body, &c); err != nil {
			t.Fatal(err)
		}
		switch b := e.do("GET", "/edge/v1/policy", c.Credential, nil); b.status {
		case http.StatusNotImplemented:
			usable++
		default:
			e.problem(b, 401, "unauthenticated")
		}
	}
	if usable != 1 {
		t.Fatalf("%d of %d rotated credentials are usable", usable, n)
	}
	if s := e.state(edgeA); s != "active" {
		t.Errorf("racing rotations left the edge %s", s)
	}
}

// TestRotationRacesNewCode: a rotation racing a new enrolment code ends
// with the old id gone, the old credential and any credential the rotation
// made refused, and the new code enrolling once.
func TestRotationRacesNewCode(t *testing.T) {
	for range 8 {
		e := newLinkEnv(t)
		ctx := context.Background()
		r := e.enrol(e.addEdge(edgeA))
		var wg sync.WaitGroup
		var rot answer
		var newCode string
		var newID string
		wg.Add(2)
		go func() { defer wg.Done(); rot = e.do("POST", "/edge/v1/credential", r.Credential, nil) }()
		go func() {
			defer wg.Done()
			res, err := e.svc.CreateEdgeEnrolmentCode(ctx, coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: edgeA})
			if err != nil {
				t.Error(err)
				return
			}
			w := recorded(t, res.(codeAnswer).VisitCreateEdgeEnrolmentCodeResponse)
			var nc coregen.EnrolmentCode
			if err := json.Unmarshal(w.Body.Bytes(), &nc); err != nil {
				t.Error(err)
				return
			}
			newCode, newID = nc.Code, nc.EdgeID
		}()
		wg.Wait()
		if newID == "" {
			return
		}
		if rot.status == 200 {
			var c struct{ Credential string }
			if err := json.Unmarshal(rot.body, &c); err != nil {
				t.Fatal(err)
			}
			e.problem(e.do("GET", "/edge/v1/policy", c.Credential, nil), 401, "unauthenticated")
		}
		e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "unauthenticated")
		if _, err := e.svc.q.GetEdge(ctx, edgeA); err == nil {
			t.Fatal("the old id still has a row")
		}
		if got := e.enrol(newCode); got.EdgeID != newID {
			t.Fatalf("enrolled as %s, want %s", got.EdgeID, newID)
		}
	}
}

// TestMalformedCredentialHeaders: whatever the Authorization header
// holds, a link route answers the one 401, never revokes the edge and
// never reaches the handler.
func TestMalformedCredentialHeaders(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	good := r.Credential
	cases := map[string]string{
		"empty":        "",
		"scheme only":  "Bearer",
		"scheme space": "Bearer ",
		"basic":        "Basic " + good,
		"no scheme":    good,
		"overlong":     "Bearer " + strings.Repeat("A", 100_000),
		"short":        "Bearer " + good[:42],
		"long":         "Bearer " + good + "A",
		"not base64":   "Bearer " + strings.Repeat("!", 43),
		"padded":       "Bearer " + good[:42] + "=",
		"std alphabet": "Bearer " + strings.ReplaceAll(good, "-", "+") + "+",
		"two spaces":   "Bearer  " + good,
		"tab":          "Bearer\t" + good,
		"newline":      "Bearer " + good + "\n",
		"nul":          "Bearer " + good[:42] + "\x00",
	}
	for name, h := range cases {
		req, _ := http.NewRequest("POST", e.ts.URL+"/edge/v1/credential", nil)
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			continue // the client or server refused the header outright
		}
		resp.Body.Close()
		if resp.StatusCode != 401 && resp.StatusCode != 400 && resp.StatusCode != 431 {
			t.Errorf("%s: answered %d", name, resp.StatusCode)
		}
	}
	// Two Authorization headers are no credential at all.
	req, _ := http.NewRequest("POST", e.ts.URL+"/edge/v1/credential", nil)
	req.Header.Add("Authorization", "Bearer "+good)
	req.Header.Add("Authorization", "Bearer "+good)
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("two headers: %d", resp.StatusCode)
	}
	row, err := e.svc.q.GetEdge(context.Background(), edgeA)
	if err != nil || row.State != "active" {
		t.Fatalf("after malformed credentials: %+v %v", row, err)
	}
	e.rotate(good) // the credential still works
}

// TestEnrolIsRateLimitedPerIP: past its allowance a client is refused
// with 429 before its code is looked at.
func TestEnrolIsRateLimitedPerIP(t *testing.T) {
	e := newLinkEnv(t)
	now := func() time.Time { return e.now }
	svc, err := New(Deps{DB: e.d, Keys: fixedKeys{}, Access: fixedRevision(7), EnrolLimit: auth.NewLimiter(time.Hour, 3, 0, now), Now: now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h, err := httpapi.New(httpapi.Options{Auth: oneUser{}, EdgeAuth: svc, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Mount(h); err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(h.Handler())
	t.Cleanup(e.ts.Close)
	code := e.addEdge(edgeA)
	wrong, _ := newToken()
	body := map[string]string{"code": string(wrong.bytes()), "version": "1"}
	for i := 0; i < 3; i++ {
		e.problem(e.do("POST", "/edge/v1/enrol", "", body), 401, "invalid_enrolment_code")
	}
	a := e.do("POST", "/edge/v1/enrol", "", body)
	if a.status != http.StatusTooManyRequests {
		t.Fatalf("the fourth try answered %d %s", a.status, a.body)
	}
	if a := e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": "1"}); a.status != http.StatusTooManyRequests {
		t.Fatalf("the right code past the limit answered %d", a.status)
	}
}

// TestIfMatchVariants: only a quoted decimal revision equal to the
// current one is accepted.
func TestIfMatchVariants(t *testing.T) {
	e := newLinkEnv(t)
	ed, _ := e.createEdge()
	p := edge.Default()
	for _, h := range []string{`*`, `0`, `W/"0"`, `"0`, `0"`, `""`, `" 0"`, `"0 "`, `"00"`, `"+0"`, `"-0"`, `"0x0"`, `"0", "1"`, `"9223372036854775808"`, `"1"`} {
		_, err := putPolicy(e, ed.ID, quoted(h), p)
		wantProblem(t, err, 412, "revision_mismatch")
	}
	if _, err := putPolicy(e, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatalf("the exact tag is refused: %v", err)
	}
}

// TestRevokedEdgeDoesNotBlockANewOne: deleting is not needed to replace a
// revoked edge, and a second live edge is refused again afterwards.
func TestRevokedEdgeDoesNotBlockANewOne(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, _ := e.createEdge()
	if _, err := e.svc.q.RevokeEdge(ctx, ed.ID); err != nil {
		t.Fatal(err)
	}
	e.createEdge()
	_, err := e.svc.CreateEdge(ctx, coregen.CreateEdgeRequestObject{Body: &coregen.EdgeCreate{Name: "Again", ObjectURL: "https://objects.example"}})
	wantProblem(t, err, 409, "edge_limit")
	_, err = e.svc.CreateEdgeEnrolmentCode(ctx, coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: ed.ID})
	wantProblem(t, err, 409, "conflict")
}

// TestVersionStrings: control characters, DEL, non-ASCII and overlong
// versions are refused before the code is consumed.
func TestVersionStrings(t *testing.T) {
	e := newLinkEnv(t)
	code := e.addEdge(edgeA)
	for _, v := range []string{"1\t", "\x007", "1\x7f", "é", "1\u202e", strings.Repeat("v", 65)} {
		e.problem(e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": v}), 400, "invalid_request")
	}
	e.enrol(code) // the code survived every refusal
}
