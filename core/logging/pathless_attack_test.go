package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
)

// Every way a log line can print an error: none may show the path or title.
func TestPathlessNeverPrintsThePathAnyWay(t *testing.T) {
	const secret = "Zq Secret Title (2031)"
	pe := func(p string) error {
		return &fs.PathError{Op: "open", Path: p, Err: syscall.ENOENT}
	}
	nested := &fs.PathError{Op: "open", Path: "/outer/" + secret,
		Err: &fs.PathError{Op: "stat", Path: "/inner/" + secret, Err: syscall.EACCES}}
	link := &os.LinkError{Op: "rename", Old: "/o/" + secret, New: "/n/" + secret, Err: syscall.EXDEV}
	cases := map[string]error{
		"plain":        pe("/m/" + secret),
		"wrapped":      fmt.Errorf("a: %w", fmt.Errorf("b %s: %w", secret, pe("/m/"+secret))),
		"deep":         fmt.Errorf("1: %w", fmt.Errorf("2: %w", fmt.Errorf("3: %w", fmt.Errorf("4: %w", pe("/m/"+secret))))),
		"join":         errors.Join(errors.New("x"), pe("/m/"+secret)),
		"nested":       nested,
		"link":         link,
		"newline":      pe("/m/" + secret + "\nforged line"),
		"link in path": &fs.PathError{Op: "open", Path: "/p/" + secret, Err: link},
		"syscallerror": &fs.PathError{Op: "open", Path: "/p/" + secret, Err: os.NewSyscallError("read", syscall.EIO)},
		"wrap in link": &os.LinkError{Op: "link", Old: secret, New: secret, Err: pe("/z/" + secret)},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			out := Pathless(in)
			var views []string
			for _, e := range func() []error {
				l := []error{out}
				for e := out; e != nil; {
					e = errors.Unwrap(e)
					if e != nil {
						l = append(l, e)
					}
				}
				return l
			}() {
				for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
					views = append(views, fmt.Sprintf(f, e))
				}
			}
			var tb, jb bytes.Buffer
			slog.New(slog.NewTextHandler(&tb, nil)).Error("x", "error", out)
			slog.New(slog.NewJSONHandler(&jb, nil)).Error("x", "error", out)
			views = append(views, tb.String(), jb.String())
			for _, v := range views {
				if strings.Contains(v, secret) || strings.Contains(v, "forged") || strings.Contains(v, "/m/") {
					t.Errorf("path leaked: %s", v)
				}
			}
		})
	}
	if !errors.Is(Pathless(cases["deep"]), fs.ErrNotExist) {
		t.Error("lost ErrNotExist")
	}
	if !errors.Is(Pathless(nested), fs.ErrPermission) {
		t.Error("lost ErrPermission")
	}
	if !errors.Is(Pathless(cases["join"]), fs.ErrNotExist) {
		t.Error("lost ErrNotExist in join")
	}
	if !errors.Is(Pathless(cases["newline"]), syscall.ENOENT) {
		t.Error("lost errno")
	}
}
