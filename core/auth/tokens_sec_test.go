package auth_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

func TestSecAccessTokenExpiryBoundary(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	if ts.AccessExpiresAt != e.clk.now().Add(auth.AccessTTL).UnixMilli() {
		t.Fatalf("access expiry %d is not now+15m", ts.AccessExpiresAt)
	}
	if ts.RefreshExpiresAt != e.clk.now().Add(auth.RefreshTTL).UnixMilli() {
		t.Fatalf("refresh expiry %d is not now+30d", ts.RefreshExpiresAt)
	}
	e.clk.t = time.UnixMilli(ts.AccessExpiresAt - 1)
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
		t.Fatalf("1ms before expiry: %v", err)
	}
	e.clk.t = time.UnixMilli(ts.AccessExpiresAt)
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("at expiry: %v", err)
	}
	e.clk.t = time.UnixMilli(ts.AccessExpiresAt + 1)
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("after expiry: %v", err)
	}
	// An expired access token is not a dead session: refresh still works.
	if _, err := e.s.Refresh(ctx, ts.RefreshToken, ""); err != nil {
		t.Fatalf("refresh after access expiry: %v", err)
	}
}

func TestSecGarbageTokensRejected(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	at := ts.AccessToken

	// Same 256 bits, different (non-canonical) final character: decodes to the
	// same bytes, must still not authenticate because it hashes differently.
	nonCanon := at[:42] + string(rune(nextSameHighBits(at[42])))
	bad := map[string]string{
		"empty":            "",
		"one char":         "x",
		"42 chars":         at[:42],
		"44 chars":         at + "A",
		"43 bad alphabet":  strings.Repeat("!", 43),
		"43 plus signs":    strings.Repeat("+", 43),
		"43 slashes":       strings.Repeat("/", 43),
		"43 A":             strings.Repeat("A", 43),
		"padded":           at + "=",
		"leading space":    " " + at,
		"trailing space":   at + " ",
		"trailing newline": at + "\n",
		"bearer prefix":    "Bearer " + at,
		"NUL inside":       at[:20] + "\x00" + at[21:],
		"1 MiB":            strings.Repeat("A", 1<<20),
		"non-canonical":    nonCanon,
		"sql quote":        "' OR '1'='1" + strings.Repeat("A", 32),
		"unicode":          strings.Repeat("é", 22),
		"standard b64":     base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xfb, 0xff}, 16))[:43],
		"session id":       ts.SessionID,
		"device id":        ts.DeviceID,
		"user id":          ts.UserID,
	}
	if nonCanon == at {
		t.Fatal("test bug: non-canonical variant equals the token")
	}
	for name, tok := range bad {
		if _, err := e.s.Authenticate(ctx, tok); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Authenticate(%s): %v", name, err)
		}
		if _, err := e.s.Refresh(ctx, tok, ""); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Refresh(%s): %v", name, err)
		}
	}
	// Failed attempts (including the access token used as refresh token)
	// must not damage the real session.
	if _, err := e.s.Refresh(ctx, ts.AccessToken, ""); !errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("access token as refresh token: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
		t.Fatalf("session damaged by garbage attempts: %v", err)
	}
}

// nextSameHighBits returns a base64url char that differs from c but shares
// its top 2 bits (the final char of a 43-char token only carries 2 bits).
func nextSameHighBits(c byte) byte {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(alpha, c)
	return alpha[(i&^15)|((i+1)&15)]
}

func TestSecTokenKindsAreNotInterchangeable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	if _, err := e.s.Authenticate(ctx, ts.RefreshToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh token as access token: %v", err)
	}
	if ts.AccessToken == ts.RefreshToken {
		t.Fatal("access and refresh tokens are identical")
	}
	// After rotation the old refresh token, now "previous", still must not
	// authenticate API calls.
	ts2, err := e.s.Refresh(ctx, ts.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Authenticate(ctx, ts.RefreshToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("previous refresh token as access token: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, ts2.AccessToken); err != nil {
		t.Fatal(err)
	}
}

func TestSecTokenStrengthAndUniqueness(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	seen := map[string]bool{}
	add := func(label, tok string) {
		t.Helper()
		b, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil || len(b) < 32 {
			t.Fatalf("%s %q: %d bytes, err %v; need >=32 random bytes", label, tok, len(b), err)
		}
		if seen[tok] {
			t.Fatalf("duplicate %s token %q", label, tok)
		}
		seen[tok] = true
	}
	add("access", ts.AccessToken)
	add("refresh", ts.RefreshToken)
	cur := ts
	for i := 0; i < 1500; i++ {
		var err error
		if cur, err = e.s.Refresh(ctx, cur.RefreshToken, ""); err != nil {
			t.Fatal(err)
		}
		add("access", cur.AccessToken)
		add("refresh", cur.RefreshToken)
	}
	// Many independent sessions too.
	for i := 0; i < 20; i++ {
		n := e.login("u1", nil, "")
		add("access", n.AccessToken)
		add("refresh", n.RefreshToken)
		for _, id := range []string{n.SessionID, n.DeviceID} {
			if len(id) != 36 || id[14] != '4' {
				t.Fatalf("id %q is not a UUIDv4", id)
			}
		}
	}
}

func TestSecOnlyHashesStoredAtEveryStage(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.is.SetIdentity(map[string]any{"sub": "u1", "name": "U"})

	verifier, authURL, err := e.begin(defaultRedirect, "")
	if err != nil {
		t.Fatal(err)
	}
	e.assertNoSecretsInDB() // flow row: only the state hash
	u, err := e.callback(authURL)
	if err != nil {
		t.Fatal(err)
	}
	e.assertNoSecretsInDB() // login code row: only the code hash
	ts, err := e.s.OIDCExchange(ctx, u.Query().Get("code"), verifier, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	e.track(ts.AccessToken, ts.RefreshToken)
	e.assertNoSecretsInDB(verifier)
	ts2, err := e.s.Refresh(ctx, ts.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	e.track(ts2.AccessToken, ts2.RefreshToken)
	e.assertNoSecretsInDB()

	// Hashes are present and the right size.
	for _, q := range []string{
		`SELECT COUNT(*) FROM sessions WHERE length(access_hash) != 32 OR length(refresh_hash) != 32 OR length(prev_refresh_hash) != 32 OR length(prev_access_hash) != 32`,
		`SELECT COUNT(*) FROM oidc_flows WHERE length(state_hash) != 32`,
	} {
		if n := e.count(q); n != 0 {
			t.Fatalf("%s: %d rows with wrong-size hashes", q, n)
		}
	}

	// Setup code never stored in the clear either.
	code, ok, err := e.s.EnsureSetupCode(ctx)
	if err != nil || !ok {
		t.Fatalf("setup code: %v %v", ok, err)
	}
	e.assertNoSecretsInDB(code, strings.ReplaceAll(code, "-", ""))
	if n := e.count(`SELECT COUNT(*) FROM setup_codes WHERE length(code_hash) != 32`); n != 0 {
		t.Fatal("setup code hash is not 32 bytes")
	}
}

type capture struct{ buf bytes.Buffer }

func (c *capture) Write(p []byte) (int, error) { return c.buf.Write(p) }

func TestSecNoSecretsInLogs(t *testing.T) {
	ctx := context.Background()
	var cap capture
	log := slog.New(slog.NewTextHandler(&lockedWriter{w: &cap}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e := newEnv(t, envOpts{log: log})
	e.login("admin", nil, "")
	ts := e.login("u1", nil, "")
	p := e.principal(ts)
	code, _, _ := e.s.EnsureSetupCode(ctx)
	_ = e.s.ClaimAdmin(ctx, p, "WRONG-WRONG-WRG")
	_ = e.s.ClaimAdmin(ctx, p, code)
	ts2, _ := e.s.Refresh(ctx, ts.RefreshToken, "192.0.2.9")
	_, _ = e.s.Refresh(ctx, ts.RefreshToken, "192.0.2.9") // reuse -> warning log
	e.track(code, ts2.AccessToken, ts2.RefreshToken)
	// Tamper with a state to exercise failure logs.
	e.is.TamperNonce = true
	v, authURL, _ := e.begin(defaultRedirect, "")
	_, _ = e.callback(authURL)
	e.track(v)
	logs := cap.buf.String()
	if logs == "" {
		t.Fatal("logger produced no output; the refresh-token reuse alone must log a warning")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.secrets {
		for _, v := range secretVariants(s) {
			if len(v) >= 6 && bytes.Contains([]byte(logs), v) {
				t.Errorf("secret %q... appears in logs", s[:6])
			}
		}
	}
}
