package auth_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

type x6Env struct {
	s    *auth.Service
	db   *sql.DB
	c    *clock
	m    *fakeMailer
	logs *lockedBuf
}

func x6New(t *testing.T, mut func(*auth.Config)) *x6Env {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	m := &fakeMailer{}
	cfg := auth.DefaultConfig()
	cfg.Mailer = m
	if mut != nil {
		mut(&cfg)
	}
	c := &clock{t: time.Now()}
	logs := &lockedBuf{}
	s, err := auth.New(d, cfg, c.now, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	return &x6Env{s: s, db: d, c: c, m: m, logs: logs}
}

// start begins an email sign-in for addr and returns the request id.
func (e *x6Env) start(t *testing.T, addr string) string {
	t.Helper()
	id, err := e.s.EmailStart(context.Background(), addr)
	if err != nil {
		t.Fatalf("start %s: %v", addr, err)
	}
	return id
}

func (e *x6Env) user(t *testing.T, email string) auth.User {
	t.Helper()
	u, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: "u " + email, Email: email})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (e *x6Env) recipients() []string {
	e.m.mu.Lock()
	defer e.m.mu.Unlock()
	var out []string
	for k := range e.m.codes {
		out = append(out, k)
	}
	return out
}

// An address that only looks like a user's (case folding of exotic
// letters, plus tags, a trailing dot, look-alike scripts) must never cause
// a code to be mailed to or accepted for someone else's account.
func TestX6EmailAddressForms(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	ada := e.user(t, "ada@example.com")
	kel := e.user(t, "kelvin@example.com")
	forms := []string{
		"ada+tag@example.com", "ada@example.com.", "ada@EXAMPLE.COM.", ".ada@example.com", "ada@@example.com",
		"ada@example.com\u200b", "\u200bada@example.com", "\u0430da@example.com", // Cyrillic a
		"ada@exämple.com", "adaı@example.com", "ADAİ@example.com", "ada@example,com", "ada%40example.com",
		"ada@example.com>", "<ada@example.com>", "\"ada\"@example.com", "ada@example.com,eve@example.net",
		"ada@example.com;eve@example.net", "ada@example.com eve@example.net",
	}
	for _, f := range forms {
		_, err := e.s.EmailStart(ctx, f)
		if err != nil && !errors.Is(err, auth.ErrInvalid) {
			t.Fatalf("start %q: %v", f, err)
		}
	}
	for _, r := range e.recipients() {
		if r != "ada@example.com" && r != "kelvin@example.com" {
			t.Fatalf("code mailed to %q", r)
		}
	}
	if len(e.m.codes["ada@example.com"]) != 0 {
		t.Fatalf("a look-alike address caused a code for ada: %v", forms)
	}
	// None of the forms can be verified with ada's real code and request
	// id. Each wrong form is a wrong try: a fresh start per form.
	for _, f := range forms {
		e.c.add(7 * time.Minute) // under the hourly ceiling
		id := e.start(t, "ada@example.com")
		code := e.m.last("ada@example.com")
		if ts, err := e.s.EmailVerify(ctx, id, f, code, dev("x"), "192.0.2.1"); err == nil {
			t.Fatalf("form %q signed in as %s with ada's code", f, ts.UserID)
		}
	}
	// The Kelvin sign lower-cases to k: same account, and the mail goes
	// only to the stored address.
	e.start(t, "Kelvin@example.com")
	if e.m.last("kelvin@example.com") == "" {
		t.Fatal("kelvin sign did not map to the ascii account")
	}
	for _, r := range e.recipients() {
		if strings.ContainsRune(r, 'K') {
			t.Fatalf("mail to non-normalised %q", r)
		}
	}
	e.c.add(7 * time.Minute)
	id := e.start(t, "ada@example.com")
	ts, err := e.s.EmailVerify(ctx, id, "ADA@Example.Com", e.m.last("ada@example.com"), dev("x"), "192.0.2.1")
	if err != nil || ts.UserID != ada.ID {
		t.Fatalf("legit sign-in %v", err)
	}
	_ = kel
}

func TestX6EmailVeryLongAndHostile(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	for _, a := range []string{
		strings.Repeat("a", 250) + "@b.cc", strings.Repeat("a", 1<<20) + "@example.com", "a@b\r\nBcc: x@y.z", "a\r\n@example.com",
		"a\u2028b@example.com", "a\u0085@example.com", "a\x00@example.com", "@", "a@", "@b", "",
	} {
		_, err := e.s.EmailStart(ctx, a)
		if !errors.Is(err, auth.ErrInvalid) {
			t.Fatalf("start %.30q: %v", a, err)
		}
		if _, err := e.s.EmailVerify(ctx, strings.Repeat("A", 43), a, "12345678", dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
			t.Fatalf("verify %.30q: %v", a, err)
		}
	}
	// 254 bytes exactly is accepted and answers like any unknown address.
	long := strings.Repeat("a", 254-len("@b.cc")) + "@b.cc"
	id, err := e.s.EmailStart(ctx, long)
	if err != nil {
		t.Fatalf("254-byte address: %v", err)
	}
	// A huge code or request id never panics or slows verify.
	_, err = e.s.EmailVerify(ctx, id, long, strings.Repeat("9", 5<<20), dev("x"), "192.0.2.1")
	if !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatal(err)
	}
	_, err = e.s.EmailVerify(ctx, strings.Repeat("A", 5<<20), long, "1", dev("x"), "192.0.2.1")
	if !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatal(err)
	}
}

// Whatever the admin may store as an email must be an address the mail
// sender will accept, or that user can never receive a code.
func TestX6EmailStoredAddressesAreDeliverable(t *testing.T) {
	e := x6New(t, nil)
	for i, a := range []string{
		"o'brien@example.com", "a+b@example.com", "a!b@example.com", "a,b@example.com", "a;b@example.com",
		"a<b@example.com", "a>b@example.com", "a\"b@example.com", "a(b)@example.com", "a\\b@example.com",
		"a[b]@example.com", "a:b@example.com", "a@[127.0.0.1]", "a@b", "ünï@exämple.com", "a@exa mple.com",
	} {
		u, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: fmt.Sprint("u", i), Email: a})
		if err != nil {
			continue // refused up front is fine
		}
		if _, perr := mail.ParseAddress(u.Email); perr != nil || strings.ContainsAny(u.Email, "<>,; ") {
			t.Errorf("CreateUser stored %q, which the mail sender (net/mail) would refuse: that user can never get a code", u.Email)
		}
	}
}

func TestX6EmailConcurrentVerifyOneSession(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	e.user(t, "ada@example.com")
	id := e.start(t, "ada@example.com")
	code := e.m.last("ada@example.com")
	var ok, bad atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev(fmt.Sprint("d", i)), "192.0.2.1")
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, auth.ErrBadEmailCode):
				bad.Add(1)
			default:
				t.Errorf("unexpected %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || bad.Load() != 7 {
		t.Fatalf("ok=%d bad=%d", ok.Load(), bad.Load())
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d sessions", n)
	}
}

func TestX6EmailAccountChangesWhileCodeLive(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	u := e.user(t, "ada@example.com")
	start := func() (string, string) {
		e.c.add(7 * time.Minute) // under the hourly ceiling
		id := e.start(t, "ada@example.com")
		return id, e.m.last("ada@example.com")
	}
	// Email changed: the old address's code signs nobody in.
	id, code := start()
	nv := "ada2@example.com"
	if _, err := e.s.UpdateUser(ctx, u.ID, auth.UserPatch{Email: &nv}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("after email change: %v", err)
	}
	// Address reassigned to someone else: the code goes to whoever owns
	// the address now (a mailbox owner), never to the previous account.
	u2 := e.user(t, "ada@example.com")
	id, code = start()
	ts, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1")
	if err != nil || ts.UserID != u2.ID {
		t.Fatalf("reassigned address: %v %v", err, ts.UserID)
	}
	// Disabled and deleted users: no session, code consumed, same error.
	dis := true
	id, code = start()
	if _, err := e.s.UpdateUser(ctx, u2.ID, auth.UserPatch{Disabled: &dis}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("disabled: %v", err)
	}
	if got := e.count(t, `SELECT COUNT(*) FROM email_codes WHERE dead = 0 AND expires_at > 0`); got != 0 {
		t.Fatalf("live rows %d after the disabled user's code was consumed", got)
	}
	n := len(e.m.codes["ada@example.com"])
	e.start(t, "ada@example.com")
	if len(e.m.codes["ada@example.com"]) != n {
		t.Fatal("mail sent to a disabled user")
	}
	en := false
	_, _ = e.s.UpdateUser(ctx, u2.ID, auth.UserPatch{Disabled: &en})
	id, code = start()
	// A fresh admin exists? DeleteUser of the last user may be refused; try.
	if err := e.s.DeleteUser(ctx, u2.ID); err == nil {
		if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
			t.Fatalf("deleted: %v", err)
		}
	}
}

func (e *x6Env) count(t *testing.T, q string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Every start makes its own row; a start never replaces or burns another,
// and the guesses one client gets are bounded by the codes it can make
// (10 an hour per address, 5 tries each), however it spreads them.
func TestX6EmailStartsAreSeparateAndGuessesBounded(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	e.user(t, "ada@example.com")
	id1 := e.start(t, "ada@example.com")
	c1 := e.m.last("ada@example.com")
	e.start(t, "ada@example.com")
	if n := e.count(t, `SELECT COUNT(*) FROM email_codes`); n != 2 {
		t.Fatalf("rows %d, want one per start", n)
	}
	if _, err := e.s.EmailVerify(ctx, id1, "ada@example.com", c1, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("the first code after a second start: %v", err)
	}
	e2 := x6New(t, nil)
	e2.user(t, "ada@example.com")
	for range 200 {
		id, _ := e2.s.EmailStart(ctx, "ada@example.com")
		for range 10 {
			_, err := e2.s.EmailVerify(ctx, id, "ada@example.com", "00000000", dev("x"), "192.0.2.1")
			if !errors.Is(err, auth.ErrBadEmailCode) {
				t.Fatal(err)
			}
		}
	}
	// 10 codes, each dead after its fifth wrong try: at most 50 guesses.
	if n := e2.count(t, `SELECT COUNT(*) FROM email_codes WHERE dead = 1 AND attempts = 4`); n != auth.EmailCodesPerHour ||
		e2.count(t, `SELECT COUNT(*) FROM email_codes`) != n {
		t.Fatalf("%d dead codes after 2000 wrong tries in an hour, want all %d", n, auth.EmailCodesPerHour)
	}
}

// Nobody who knows an address can make its owner see a refusal: there is
// no per-address 429. The most they can do is spend the address's mail
// allowance (documented); a code the owner already holds keeps working.
func TestX6EmailVictimNeverRefused(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	e.user(t, "victim@example.com")
	held := e.start(t, "victim@example.com")
	heldCode := e.m.last("victim@example.com")
	for range 30 {
		for range 5 { // attacker
			if _, err := e.s.EmailStart(ctx, "victim@example.com"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.s.EmailStart(ctx, "victim@example.com"); err != nil { // victim
			t.Fatalf("the victim was refused: %v", err)
		}
	}
	if _, err := e.s.EmailVerify(ctx, held, "victim@example.com", heldCode, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("the victim's held code: %v", err)
	}
}

func TestX6EmailCodesTableBounded(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	// All but 50 of the cap written directly (10000 starts through the
	// service take minutes under -race), then 150 real starts.
	now := e.c.now().UnixMilli()
	if _, err := e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at)
		SELECT CAST('filler-request-' || i AS BLOB), 'filler' || i || '@example.com', CAST('filler-hmac-' || i AS BLOB), 0, 0, ?, ? FROM n`,
		auth.MaxLiveEmailCodes-50, now, now+auth.EmailCodeTTL.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	for i := range 150 {
		_, _ = e.s.EmailStart(ctx, fmt.Sprintf("ghost%d@example.com", i))
	}
	if n := e.count(t, `SELECT COUNT(*) FROM email_codes`); n > auth.MaxLiveEmailCodes {
		t.Fatalf("email_codes holds %d rows for unknown addresses, over the cap %d", n, auth.MaxLiveEmailCodes)
	}
}

func TestX6EmailNoSecretsInLogs(t *testing.T) {
	ctx := context.Background()
	e := x6New(t, nil)
	e.user(t, "ada@example.com")
	id := e.start(t, "ada@example.com")
	code := e.m.last("ada@example.com")
	_, _ = e.s.EmailVerify(ctx, id, "ada@example.com", "00000000", dev("x"), "192.0.2.1")
	_, _ = e.s.EmailVerify(ctx, id, "nobody@example.com", code, dev("x"), "192.0.2.1")
	_, _ = e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1")
	e.start(t, "nobody@example.com")
	_, _ = e.s.EmailStart(ctx, "bad address")
	for range 20 { // past a ceiling: the warning names no address
		_, _ = e.s.EmailStart(ctx, "ada@example.com")
	}
	l := e.logs.String()
	if strings.Contains(l, code) || strings.Contains(l, id) || strings.Contains(l, "ada@example.com") || strings.Contains(l, "nobody@example.com") {
		t.Fatalf("log leaks: %s", l)
	}
	// And the stored row is an HMAC, not the code.
	var h []byte
	if err := e.db.QueryRow(`SELECT code_hmac FROM email_codes LIMIT 1`).Scan(&h); err == nil && bytes.Contains(h, []byte(code)) {
		t.Fatal("code stored raw")
	}
}

func TestX6EmailKeyRotatedBetweenStartAndVerify(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := &clock{t: time.Now()}
	mk := func(key byte) (*auth.Service, *fakeMailer) {
		m := &fakeMailer{}
		cfg := auth.DefaultConfig()
		cfg.Mailer = m
		cfg.HMACKey = bytes.Repeat([]byte{key}, 32)
		s, err := auth.New(d, cfg, c.now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s, m
	}
	s1, m1 := mk(1)
	if _, err := s1.CreateUser(ctx, auth.CreateUserParams{DisplayName: "a", Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, _ := s1.EmailStart(ctx, "ada@example.com")
	code := m1.last("ada@example.com")
	s2, m2 := mk(2)
	if _, err := s2.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("rotated key: %v", err)
	}
	// A new start under the new key works at once: starts are separate.
	id, _ = s2.EmailStart(ctx, "ada@example.com")
	if _, err := s2.EmailVerify(ctx, id, "ada@example.com", m2.last("ada@example.com"), dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("new code under the new key: %v", err)
	}
	// Short configured keys are refused.
	cfg := auth.DefaultConfig()
	cfg.HMACKey = []byte("short")
	if _, err := auth.New(d, cfg, c.now, nil); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestX6AuthKeyFileHostile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := filepath.Join(dir, auth.KeyFile)
	// A directory, a symlink out of the root, a huge file, a loose mode.
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.LoadOrCreateKey(root, nil); err == nil {
		t.Fatal("directory accepted as key")
	}
	_ = os.Remove(p)
	outside := filepath.Join(t.TempDir(), "k")
	_ = os.WriteFile(outside, bytes.Repeat([]byte{7}, 64), 0o600)
	if err := os.Symlink(outside, p); err != nil {
		t.Fatal(err)
	}
	if k, err := auth.LoadOrCreateKey(root, nil); err == nil {
		t.Fatalf("symlink out of the data dir followed (%d bytes)", len(k))
	}
	_ = os.Remove(p)
	_ = os.WriteFile(p, bytes.Repeat([]byte{1}, 1<<20), 0o600)
	if _, err := auth.LoadOrCreateKey(root, nil); err == nil {
		t.Fatal("1 MiB key accepted")
	}
	_ = os.WriteFile(p, bytes.Repeat([]byte{1}, 40), 0o644)
	if _, err := auth.LoadOrCreateKey(root, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	// Concurrent first starts agree.
	dir2 := t.TempDir()
	r2, _ := os.OpenRoot(dir2)
	defer r2.Close()
	keys := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i], _ = auth.LoadOrCreateKey(r2, nil)
		}()
	}
	wg.Wait()
	for _, k := range keys {
		if len(k) != 32 || !bytes.Equal(k, keys[0]) {
			t.Fatal("racing starts disagree")
		}
	}
}
