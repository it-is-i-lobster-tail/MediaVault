package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

const pathsValue = "q7\xf1\xf2\xf3Zx\xe4\xe5W9k\xd1\xd2vJ"

func noValue(t *testing.T, what, out string) {
	t.Helper()
	for i := 0; i+4 <= len(pathsValue); i++ {
		if strings.Contains(out, pathsValue[i:i+4]) {
			t.Errorf("%s prints part of the secret", what)
			return
		}
	}
}

// TestSecretOtherPrintPaths covers what the shape matrix does not: slog
// groups and With, errors built from the value, map keys, []any, and
// both slog handlers on the configuration.
func TestSecretOtherPrintPaths(t *testing.T) {
	s := NewSecret(pathsValue)
	for name, h := range map[string]func(*bytes.Buffer) slog.Handler{
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var b bytes.Buffer
		l := slog.New(h(&b)).With("with", s).WithGroup("grp")
		l.Info("m", "any", s, slog.Any("a", s), slog.Group("g", "inner", s), "ptr", &s, "slice", []any{s}, "map", map[string]Secret{"k": s})
		l.Info("m", "cfg", Server{URLSigningKey: s, OIDC: OIDC{ClientSecret: s}, SignIn: SignIn{AuthKey: s}}, "oidc", OIDC{ClientSecret: s})
		noValue(t, "slog "+name, b.String())
	}
	err := errors.Join(fmt.Errorf("a %v", s), fmt.Errorf("b %+v %#v %s %q %x", s, s, s, s, s), fmt.Errorf("c %w", errors.New(fmt.Sprint([]any{s}))))
	noValue(t, "errors.Join", err.Error())
	noValue(t, "[]any", fmt.Sprintf("%v %+v %#v", []any{s}, []any{&s}, map[any]any{1: s}))
	noValue(t, "map keyed by Secret", fmt.Sprintf("%v %#v", map[Secret]int{s: 1}, map[Secret]int{s: 1}))
	j, _ := json.Marshal(map[string]any{"s": s, "p": &s, "c": Server{URLSigningKey: s}})
	noValue(t, "json", string(j))
	if b, err := json.Marshal(map[Secret]int{s: 1}); err == nil {
		noValue(t, "json map key", string(b))
	}
}

// TestSecretZeroAndCopies: zero value, copies, == and Equal.
func TestSecretZeroAndCopies(t *testing.T) {
	var z Secret
	if z.Reveal() != "" || z.IsSet() || !z.Equal(Secret{}) || !z.Equal(NewSecret("")) || z.Equal(NewSecret("x")) || NewSecret("x").Equal(z) {
		t.Fatal("zero Secret misbehaves")
	}
	for _, v := range []string{"%v", "%+v", "%#v", "%s", "%d", "%p"} {
		noValue(t, "zero "+v, fmt.Sprintf(v, z))
	}
	if fmt.Sprint(z) != "[redacted]" {
		t.Errorf("zero prints %q", fmt.Sprint(z))
	}
	if b, err := json.Marshal(z); err != nil || string(b) != `"[redacted]"` {
		t.Errorf("zero json %q %v", b, err)
	}
	if NewSecret("").IsSet() {
		t.Error("NewSecret(\"\") is set")
	}
	a := NewSecret("same")
	cp := a
	if cp.Reveal() != "same" || !a.Equal(cp) || a != cp {
		t.Error("a copy does not behave as the original")
	}
	b := NewSecret("same")
	if !a.Equal(b) {
		t.Error("Equal false for equal values")
	}
	// Documented trap: == compares where the value is held.
	if a == b {
		t.Error("== on two Secrets from equal strings is true: the design says it compares holders")
	}
	if a.Equal(NewSecret("same2")) || a.Equal(NewSecret("sam")) || a.Equal(NewSecret("")) {
		t.Error("Equal true for different values")
	}
}

// TestSecretConcurrentReaders runs under -race.
func TestSecretConcurrentReaders(t *testing.T) {
	s := NewSecret(pathsValue)
	o := NewSecret(pathsValue)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				if s.Reveal() != pathsValue || !s.IsSet() || !s.Equal(o) {
					t.Error("wrong read")
					return
				}
				_ = fmt.Sprint(s)
				cp := s
				_ = cp.Reveal()
			}
		}()
	}
	wg.Wait()
}

// TestServerRandomSecretsNeverPrinted: every secret field of a whole
// Server holds different random bytes (no letters of any field name),
// and none prints in any shape, through slog groups and With, or in JSON.
func TestServerRandomSecretsNeverPrinted(t *testing.T) {
	vals := [][]byte{
		[]byte("\xc3\x91\xe2\xf0\x9b\x81r7\xd4\xaaZ\x95\xfb\x1e\xb2\x8c"),
		[]byte("\x9d\xe1\xc7\xf6\x83\xa9\xb5\xd0\x8e\xf2\x91\xc9\xe7\xbb\xa1\xd6"),
		[]byte("\xf3\xb8\xa4\xcd\x97\xe9\x82\xd1\xb6\xaf\xc5\x93\xea\xf7\x8d\xb9"),
		[]byte("\xe6\xc2\x9a\xd9\xb4\x87\xf1\xa3\xcb\x92\xe5\xbd\x8f\xd7\xa6\xc4"),
		[]byte("\xd8\xa7\xf5\xb1\x9c\xe3\xc6\x84\xaa\xdd\x97\xf9\xb3\xc8\xe1\x8a"),
	}
	c := Server{
		URLSigningKey: NewSecret(string(vals[0])),
		OIDC:          OIDC{ClientSecret: NewSecret(string(vals[1]))},
		SignIn:        SignIn{AuthKey: NewSecret(string(vals[2])), SMTP: SMTP{Password: NewSecret(string(vals[3]))}},
		Database:      Database{PostgresURL: NewSecret(string(vals[4]))},
	}
	secrettest.NeverPrinted(t, "Server", c, vals...)
	secrettest.NeverPrinted(t, "OIDC", c.OIDC, vals...)
	secrettest.NeverPrinted(t, "SignIn", c.SignIn, vals...)
	secrettest.NeverPrinted(t, "Database", c.Database, vals...)
	var all []string
	for _, h := range []func(*bytes.Buffer) slog.Handler{
		func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var b bytes.Buffer
		l := slog.New(h(&b)).With("cfg", c).WithGroup("g")
		l.Info("m", slog.Any("cfg", c), slog.Group("grp", slog.Any("cfg", &c)), "oidc", c.OIDC, "signin", &c.SignIn)
		all = append(all, b.String())
	}
	j, _ := json.Marshal(c)
	all = append(all, string(j), fmt.Sprintf("%#v %+v %v", c, &c, c.OIDC))
	for _, out := range all {
		for _, v := range vals {
			for i := 0; i+4 <= len(v); i++ {
				if strings.Contains(out, string(v[i:i+4])) {
					t.Fatalf("a print holds part of a secret: %.60q", out)
				}
			}
		}
	}
}
