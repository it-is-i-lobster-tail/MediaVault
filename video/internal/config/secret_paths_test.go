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
