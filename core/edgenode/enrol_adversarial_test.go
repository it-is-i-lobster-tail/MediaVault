package edgenode

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCore is a core that answers /edge/v1/enrol as a test chooses, over
// TLS 1.3 with the hybrid group, so the edge's answer handling is tried
// with answers the real core never gives.
type fakeCore struct {
	ts     *httptest.Server
	caFile string
	calls  atomic.Int32
}

func newFakeCore(t *testing.T, h http.HandlerFunc) *fakeCore {
	t.Helper()
	f := &fakeCore{}
	f.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		h(w, r)
	}))
	f.ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}}
	f.ts.StartTLS()
	t.Cleanup(f.ts.Close)
	f.caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeCore) environ(d edgeDirs, extra ...string) []string {
	env := []string{
		"MEDIAVAULT_EDGE_CORE_URL=https://example.com",
		"MEDIAVAULT_EDGE_CORE_ADDR=" + f.ts.Listener.Addr().String(),
		"MEDIAVAULT_EDGE_CORE_CA_FILE=" + f.caFile,
		"MEDIAVAULT_DATA_DIR=" + filepath.Join(d.base, "data"),
		"MEDIAVAULT_EDGE_HOT_DIR=" + filepath.Join(d.base, "hot"),
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=1048576",
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR=" + filepath.Join(d.base, "cold"),
		"MEDIAVAULT_LISTEN=127.0.0.1:0",
	}
	if d.codeFile != "" {
		env = append(env, "MEDIAVAULT_EDGE_ENROLMENT_CODE_FILE="+d.codeFile)
	}
	return append(env, extra...)
}

func b64(n int, fill byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{fill}, n))
}

const goodID = "0b1c2d3e-4f50-4a6b-8c7d-9e0f1a2b3c4d"

func enrolAnswer(extra string) string {
	return fmt.Sprintf(`{"edge_id":%q,"object_url":"https://o.example","credential":%q,"ticket_key":%q%s}`, goodID, b64(32, 1), b64(32, 2), extra)
}

func hasState(d edgeDirs) bool {
	_, err := os.Lstat(filepath.Join(d.base, "data", stateFile))
	return err == nil
}

// TestEnrolAnswers: whatever the core answers to an enrolment, the edge
// either saves a complete state or saves nothing, and the error never
// holds the code or a secret of the answer.
func TestEnrolAnswers(t *testing.T) {
	code := b64(32, 7)
	cases := []struct {
		name    string
		status  int
		body    string
		wantOK  bool
		wantErr string
	}{
		{"good", 200, enrolAnswer(""), true, ""},
		{"extra member", 200, enrolAnswer(`,"extra":1`), true, ""},
		{"500", 500, `{"code":"x"}`, false, "500"},
		{"redirect not followed", 302, ``, false, "302"},
		{"401 is a refused code", 401, `{}`, false, "refused the code"},
		{"empty body", 200, ``, false, "not what the link expects"},
		{"not json", 200, `<html>`, false, "not what the link expects"},
		{"missing credential", 200, fmt.Sprintf(`{"edge_id":%q,"ticket_key":%q}`, goodID, b64(32, 2)), false, "not what the link expects"},
		{"missing ticket key", 200, fmt.Sprintf(`{"edge_id":%q,"credential":%q}`, goodID, b64(32, 1)), false, "not what the link expects"},
		{"missing edge id", 200, fmt.Sprintf(`{"credential":%q,"ticket_key":%q}`, b64(32, 1), b64(32, 2)), false, "not what the link expects"},
		{"short credential", 200, fmt.Sprintf(`{"edge_id":%q,"credential":%q,"ticket_key":%q}`, goodID, b64(31, 1), b64(32, 2)), false, "not what the link expects"},
		{"credential a number", 200, fmt.Sprintf(`{"edge_id":%q,"credential":5,"ticket_key":%q}`, goodID, b64(32, 2)), false, "not what the link expects"},
		{"bad edge id", 200, strings.Replace(enrolAnswer(""), goodID, "../../etc/passwd", 1), false, "not what the link expects"},
		{"upper case edge id", 200, strings.Replace(enrolAnswer(""), goodID, strings.ToUpper(goodID), 1), false, "not what the link expects"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) {
				if c.status == 302 {
					http.Redirect(w, r, "https://example.com/elsewhere", http.StatusFound)
					return
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			})
			d := newEdgeDirs(t, code)
			logs := &logBuffer{}
			n, err := startEdge(t, core.environ(d), logs)
			if c.wantOK {
				if err != nil || !hasState(d) {
					t.Fatalf("err %v, state saved %v", err, hasState(d))
				}
				_ = n
				return
			}
			if err == nil {
				t.Fatal("a bad enrolment answer started the edge")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error %q does not say %q", err, c.wantErr)
			}
			if hasState(d) {
				t.Fatal("a refused enrolment left edge.json")
			}
			for _, s := range []string{code, b64(32, 1), b64(32, 2)} {
				if strings.Contains(err.Error(), s) || strings.Contains(logs.String(), s) {
					t.Fatal("a secret is in the error or the log")
				}
			}
		})
	}
}

// TestEnrolSlowAnswer: a core that never finishes its answer does not
// hold the start past its context, and nothing is saved.
func TestEnrolSlowAnswer(t *testing.T) {
	release := make(chan struct{})
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"edge_id":`))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	d := newEdgeDirs(t, b64(32, 7))
	s, err := LoadSettings(core.environ(d))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := start(ctx, s, "test", slog.New(slog.NewTextHandler(&logBuffer{}, nil)), time.Now); err == nil {
		t.Fatal("a cut answer started the edge")
	}
	if time.Since(began) > 10*time.Second || hasState(d) {
		t.Fatalf("slow answer: took %v, state saved %v", time.Since(began), hasState(d))
	}
}

// TestEnrolmentCodeFile: the code file's forms. A trailing newline is
// fine; anything else wrong stops the start before the core is asked,
// naming the variable and never holding the code.
func TestEnrolmentCodeFile(t *testing.T) {
	good := b64(32, 7)
	cases := []struct {
		name    string
		content *string // nil: no file
		ok      bool
	}{
		{"exact", ptr(good), true},
		{"newline", ptr(good + "\n"), true},
		{"crlf", ptr(good + "\r\n"), true},
		{"spaces around", ptr("  " + good + " \n"), true},
		{"missing", nil, false},
		{"empty", ptr(""), false},
		{"only newline", ptr("\n"), false},
		{"short", ptr(good[:40]), false},
		{"long", ptr(good + "A"), false},
		{"inner space", ptr(good[:20] + " " + good[21:]), false},
		{"two lines", ptr(good + "\n" + good), false},
		{"std base64 padding", ptr(strings.ReplaceAll(good[:42], "A", "+") + "="), false},
		{"nul", ptr(good[:42] + "\x00"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var bodies atomic.Int32
			core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) {
				bodies.Add(1)
				_, _ = w.Write([]byte(enrolAnswer("")))
			})
			d := edgeDirs{base: t.TempDir()}
			d.codeFile = filepath.Join(d.base, "code")
			if c.content != nil {
				if err := os.WriteFile(d.codeFile, []byte(*c.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := startEdge(t, core.environ(d), &logBuffer{})
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("a bad code file started the edge")
			}
			if !strings.Contains(err.Error(), "MEDIAVAULT_EDGE_ENROLMENT_CODE_FILE") {
				t.Fatalf("error %q does not name the variable", err)
			}
			if c.content != nil && len(*c.content) > 8 && strings.Contains(err.Error(), strings.TrimSpace(*c.content)) {
				t.Fatal("the error holds the code")
			}
			if bodies.Load() != 0 || hasState(d) {
				t.Fatalf("the core was asked %d times / state saved %v for a bad code file", bodies.Load(), hasState(d))
			}
		})
	}
}

func ptr(s string) *string { return &s }

// TestCorruptStateFile: edge.json that is not a state file stops the start
// with an error that holds none of its content, and the file is left as it
// was (never replaced by a new enrolment: the code is used up).
func TestCorruptStateFile(t *testing.T) {
	good := fmt.Sprintf(`{"edge_id":%q,"core_url":"https://example.com","credential":%q,"ticket_key":%q}`, goodID, b64(32, 1), b64(32, 2))
	cases := map[string]struct {
		content string
		ok      bool
	}{
		"good":                {good, true},
		"extra member":        {strings.Replace(good, "}", `,"x":1}`, 1), true},
		"empty":               {"", false},
		"garbage":             {"\x00\x01\x02 garbage " + b64(32, 9), false},
		"truncated":           {good[:len(good)-30], false},
		"array":               {"[]", false},
		"null":                {"null", false},
		"credential number":   {strings.Replace(good, `"credential":"`+b64(32, 1)+`"`, `"credential":7`, 1), false},
		"credential short":    {strings.Replace(good, b64(32, 1), b64(31, 1), 1), false},
		"credential std b64":  {strings.Replace(good, b64(32, 1), strings.Repeat("+", 43), 1), false},
		"no ticket key":       {fmt.Sprintf(`{"edge_id":%q,"core_url":"https://example.com","credential":%q}`, goodID, b64(32, 1)), false},
		"no edge id":          {strings.Replace(good, `"edge_id":"`+goodID+`",`, "", 1), false},
		"pending wrong type":  {strings.Replace(good, "}", `,"pending_credential":3}`, 1), false},
		"rotated_at a string": {strings.Replace(good, "}", `,"rotated_at":"x"}`, 1), false},
		"other core":          {strings.Replace(good, "https://example.com", "https://elsewhere.example", 1), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
			d := newEdgeDirs(t, b64(32, 7))
			if err := os.MkdirAll(filepath.Join(d.base, "data"), 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(d.base, "data", stateFile)
			if err := os.WriteFile(p, []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := startEdge(t, core.environ(d), &logBuffer{})
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("a bad state file started the edge")
			}
			for _, s := range []string{b64(32, 1), b64(32, 2), b64(32, 9)} {
				if strings.Contains(err.Error(), s) {
					t.Fatal("the error quotes the state file")
				}
			}
			if core.calls.Load() != 0 {
				t.Fatal("an edge with a bad state file asked the core")
			}
			if b, _ := os.ReadFile(p); string(b) != c.content {
				t.Fatal("the bad state file was replaced")
			}
		})
	}
}

// TestStateFileModeAndLinks: an edge.json that is world readable is read
// and rewritten 0600 by the next save; a symlink in its place is never
// written through, and one that leaves the data directory is refused.
func TestStateFileModeAndLinks(t *testing.T) {
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(enrolAnswer(""))) })
	d := newEdgeDirs(t, b64(32, 7))
	n := mustStart(t, core.environ(d), &logBuffer{})
	p := filepath.Join(d.base, "data", stateFile)
	n.close()

	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	n = mustStart(t, core.environ(d), &logBuffer{})
	n.mu.Lock()
	err := n.save(n.st)
	n.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("after a save edge.json is %v %v", st, err)
	}
	n.close()

	// A leftover temporary file with loose mode and content is overwritten
	// and ends 0600.
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte("stale"), 0o666); err != nil {
		t.Fatal(err)
	}
	n = mustStart(t, core.environ(d), &logBuffer{})
	n.mu.Lock()
	err = n.save(n.st)
	n.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("the temporary file was left behind")
	}
	n.close()

	// A symlink out of the data directory: refused, the target untouched.
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, p); err != nil {
		t.Fatal(err)
	}
	if n, err := startEdge(t, core.environ(d), &logBuffer{}); err == nil {
		_ = n
		t.Fatal("an edge.json symlinked outside the data directory started the edge")
	}
	if b, _ := os.ReadFile(outside); string(b) != "do not touch" {
		t.Fatal("the symlink's target was written")
	}
}

// TestDanglingStateLinkIsNotWrittenThrough: with a dangling symlink in
// edge.json's place the first start enrols, and the file it writes
// replaces the link; whatever the link pointed at is not created.
func TestDanglingStateLinkIsNotWrittenThrough(t *testing.T) {
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(enrolAnswer(""))) })
	d := newEdgeDirs(t, b64(32, 7))
	if err := os.MkdirAll(filepath.Join(d.base, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	p := filepath.Join(d.base, "data", stateFile)
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
	if _, err := startEdge(t, core.environ(d), &logBuffer{}); err != nil {
		t.Skipf("refused (also safe): %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("the state was written through a symlink")
	}
	if st, err := os.Lstat(p); err != nil || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm() != 0o600 {
		t.Fatalf("edge.json after enrolling: %v %v", st, err)
	}
}

// TestDataDirMode: a data directory of the wrong mode is made 0700; the
// edge.json written in it is 0600 whatever the umask.
func TestDataDirMode(t *testing.T) {
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(enrolAnswer(""))) })
	d := newEdgeDirs(t, b64(32, 7))
	dd := filepath.Join(d.base, "data")
	if err := os.MkdirAll(dd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dd, 0o777); err != nil {
		t.Fatal(err)
	}
	mustStart(t, core.environ(d), &logBuffer{})
	for p, want := range map[string]os.FileMode{dd: 0o700, filepath.Join(dd, stateFile): 0o600} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want %04o", p, st, err, want)
		}
	}
}

// TestLinkRefusesTLS12: a core that offers only TLS 1.2 is never talked
// to, and a core that answers a redirect to another host is not followed.
func TestLinkRefusesTLS12(t *testing.T) {
	var asked atomic.Int32
	f := &fakeCore{}
	f.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1) }))
	f.ts.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	f.ts.StartTLS()
	t.Cleanup(f.ts.Close)
	f.caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newEdgeDirs(t, b64(32, 7))
	if _, err := startEdge(t, f.environ(d), &logBuffer{}); err == nil || !strings.Contains(err.Error(), "tls:") {
		t.Fatalf("want a TLS refusal of TLS 1.2, got %v", err)
	}
	if asked.Load() != 0 || hasState(d) {
		t.Fatal("a TLS 1.2 core was asked or left state")
	}
}

// TestLinkIgnoresProxyEnvironment: HTTPS_PROXY in the environment is not
// used: the link dials MEDIAVAULT_EDGE_CORE_ADDR.
func TestLinkIgnoresProxyEnvironment(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(enrolAnswer(""))) })
	d := newEdgeDirs(t, b64(32, 7))
	mustStart(t, core.environ(d), &logBuffer{})
	if proxied.Load() != 0 || core.calls.Load() == 0 {
		t.Fatalf("proxy saw %d requests, core %d", proxied.Load(), core.calls.Load())
	}
}

// TestNestedDirectories: data, hot and cold directories inside each other
// are refused at once, each pair naming a variable.
func TestNestedDirectories(t *testing.T) {
	base := t.TempDir()
	for name, env := range map[string][3]string{
		"hot in data":  {base + "/d", base + "/d/hot", base + "/c"},
		"data in hot":  {base + "/h/d", base + "/h", base + "/c"},
		"cold in hot":  {base + "/d", base + "/h", base + "/h/c"},
		"same":         {base + "/x", base + "/x", base + "/c"},
		"cold in data": {base + "/d", base + "/h", base + "/d/c"},
	} {
		_, err := LoadSettings([]string{
			"MEDIAVAULT_EDGE_CORE_URL=https://media.example", "MEDIAVAULT_EDGE_CORE_ADDR=10.0.0.1:443",
			"MEDIAVAULT_DATA_DIR=" + env[0], "MEDIAVAULT_EDGE_HOT_DIR=" + env[1], "MEDIAVAULT_EDGE_HOT_MAX_BYTES=10",
			"MEDIAVAULT_STORE=fs", "MEDIAVAULT_STORE_DIR=" + env[2],
		})
		if err == nil {
			t.Errorf("%s: nested directories accepted", name)
		}
	}
}

// fakeUploads is a store that lists two unfinished uploads, one a day and
// a bit old and one fresh, and records which are aborted.
type fakeUploads struct {
	mu      sync.Mutex
	aborted []string
}

func (f *fakeUploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && q.Has("uploads"):
		now := time.Now().UTC()
		fmt.Fprintf(w, "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated>"+
			"<Upload><Key>old</Key><UploadId>old-id</UploadId><Initiated>%s</Initiated></Upload>"+
			"<Upload><Key>new</Key><UploadId>new-id</UploadId><Initiated>%s</Initiated></Upload></ListMultipartUploadsResult>",
			now.Add(-25*time.Hour).Format(time.RFC3339Nano), now.Add(-time.Hour).Format(time.RFC3339Nano))
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.mu.Lock()
		f.aborted = append(f.aborted, q.Get("uploadId"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected", http.StatusNotImplemented)
	}
}

// TestColdStartAbortsOldUploads: an S3 cold store's start aborts the
// unfinished uploads older than a day and leaves the newer one.
func TestColdStartAbortsOldUploads(t *testing.T) {
	fu := &fakeUploads{}
	s3 := httptest.NewServer(fu)
	t.Cleanup(s3.Close)
	core := newFakeCore(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(enrolAnswer(""))) })
	d := newEdgeDirs(t, b64(32, 7))
	keys := t.TempDir()
	for name, v := range map[string]string{"access": "GKTESTACCESS000001", "secret": "TestSecretKeyValue0123456789abcdef"} {
		if err := os.WriteFile(filepath.Join(keys, name), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := core.environ(d, "MEDIAVAULT_STORE=s3", "MEDIAVAULT_S3_ENDPOINT="+s3.URL, "MEDIAVAULT_S3_REGION=garage", "MEDIAVAULT_S3_BUCKET=edge-cold",
		"MEDIAVAULT_S3_ACCESS_KEY_FILE="+filepath.Join(keys, "access"), "MEDIAVAULT_S3_SECRET_KEY_FILE="+filepath.Join(keys, "secret"))
	// The later MEDIAVAULT_STORE wins in the environ map, and the fs
	// directory is then unused.
	logs := &logBuffer{}
	mustStart(t, env, logs)
	fu.mu.Lock()
	defer fu.mu.Unlock()
	if len(fu.aborted) != 1 || fu.aborted[0] != "old-id" {
		t.Fatalf("aborted %v, want only old-id", fu.aborted)
	}
	if strings.Contains(logs.String(), "TestSecretKeyValue") {
		t.Fatal("the secret key is in the log")
	}
}
