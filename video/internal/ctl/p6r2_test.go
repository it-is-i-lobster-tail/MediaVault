package ctl

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Regression tests for the phase 6 second fix round (R5, R6).

// runStdin runs mediavaultctl against the fake with stdin as its input.
func (f *fakeServer) runStdin(stdin io.Reader, args ...string) result {
	var out, errb bytes.Buffer
	env := Env{
		Stdout: &out, Stderr: &errb, Stdin: stdin, ConfigDir: f.cfg,
		Getenv: func(k string) string {
			if k == "MEDIAVAULT_CTL_SERVER" {
				return f.base()
			}
			return ""
		},
		OpenBrowser: func(string) error { return fmt.Errorf("no browser in this test") },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code := Run(ctx, args, env)
	return result{code, out.String(), errb.String()}
}

// R5: `pair approve` without --yes and without a terminal to ask on
// refuses with a usage error naming --yes, before any request: it never
// approves silently. A pipe (even one holding "y") and /dev/null alike.
func TestP6PairApproveNeedsYesWithoutTerminal(t *testing.T) {
	s := newSigninFake(t)
	if r := s.run("login"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	if _, err := pw.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	for name, in := range map[string]io.Reader{"/dev/null": null, "pipe": pr, "reader": strings.NewReader("yes\n")} {
		r := s.runStdin(in, "pair", "approve", "ABCD-EFGH")
		if r.code != ExitUsage || !strings.Contains(r.stderr, "--yes") || strings.Contains(r.stdout, "Approved") {
			t.Errorf("%s: approve without --yes: %d %q %q", name, r.code, r.stdout, r.stderr)
		}
	}
	s.mu.Lock()
	seen := strings.Join(s.pairCodes, "|")
	s.mu.Unlock()
	if seen != "" {
		t.Fatalf("requests sent before the refusal: %s", seen)
	}
	if r := s.runStdin(null, "pair", "approve", "ABCD-EFGH", "--yes"); r.code != 0 || !strings.Contains(r.stdout, "Approved") {
		t.Fatalf("approve --yes from /dev/null: %d %q", r.code, r.stderr)
	}
}

// R6: the output filter passes the zero-width non-joiner and joiner
// (Persian and Indic names, emoji sequences) and still drops the bidi
// controls.
func TestP6ControlFilterKeepsJoiners(t *testing.T) {
	var b bytes.Buffer
	f := &controlFilter{w: &b}
	in := "می\u200cخواهم \U0001F469\u200d\U0001F4BB a\u202eb\u200ec\u200fd\u2066e\n"
	_, _ = f.Write([]byte(in))
	if got, want := b.String(), "می\u200cخواهم \U0001F469\u200d\U0001F4BB abcde\n"; got != want {
		t.Fatalf("%+q, want %+q", got, want)
	}
}
