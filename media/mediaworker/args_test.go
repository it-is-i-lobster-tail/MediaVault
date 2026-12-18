package mediaworker

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

// goldenInput is the input URL as golden files spell it. Children read
// fd 3 as /proc/self/fd/3 on Linux and /dev/fd/3 elsewhere (inputURL); the
// tests replace inputURL with this so one set of golden files holds on
// every platform without loosening any comparison.
const goldenInput = "file:/proc/self/fd/3"

// normaliseInput returns args with the platform's inputURL spelled as
// goldenInput.
func normaliseInput(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == inputURL {
			a = goldenInput
		}
		out[i] = a
	}
	return out
}

// checkGolden compares args (normalised) with testdata/golden/name.golden,
// rewriting it under -update.
func checkGolden(t *testing.T, name string, args []string) {
	t.Helper()
	got := strings.Join(normaliseInput(args), "\n") + "\n"
	path := filepath.Join("testdata", "golden", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if string(want) != got {
		t.Errorf("argument list changed; review and run with -update\n--- want\n%s--- got\n%s", want, got)
	}
}

type argVector struct {
	name string
	args []string
	// kind is "probe" or "image".
	kind string
}

func vectors() []argVector {
	var vs []argVector
	vs = append(vs,
		argVector{"probe_media", probeArgs(probeOptions{Input: inputURL, Formats: mediaFormats}), "probe"},
		argVector{"probe_image", probeArgs(probeOptions{Input: inputURL, Formats: imageFormats}), "probe"},
	)
	out := func(w, h int, i int) scaleOutput {
		return scaleOutput{Width: w, Height: h, Output: "file:/scratch/job-1/out" + strconv.Itoa(i) + ".jpg"}
	}
	cases := []struct {
		name string
		o    imageOptions
	}{
		{"image_frame_noseek_1out", imageOptions{Input: inputURL, Formats: mediaFormats, StreamIndex: 0, Outputs: []scaleOutput{out(160, 90, 0)}}},
		{"image_frame_seek_2out", imageOptions{Input: inputURL, Formats: mediaFormats, SeekMS: 1234, StreamIndex: 1, Outputs: []scaleOutput{out(320, 180, 0), out(64, 36, 1)}}},
		{"image_frame_seek_4out", imageOptions{Input: inputURL, Formats: mediaFormats, SeekMS: 3600000 + 5, StreamIndex: 0, Outputs: []scaleOutput{out(3840, 2160, 0), out(1280, 720, 1), out(640, 360, 2), out(16, 8, 3)}}},
		{"image_file", imageOptions{Input: inputURL, Formats: imageFormats, StreamIndex: 0, Outputs: []scaleOutput{out(50, 40, 0)}}},
		{"image_embedded_stream3", imageOptions{Input: inputURL, Formats: mediaFormats, StreamIndex: 3, Outputs: []scaleOutput{out(200, 300, 0)}}},
	}
	for _, c := range cases {
		vs = append(vs, argVector{c.name, imageArgs(c.o), "image"})
	}
	return vs
}

func TestArgsGolden(t *testing.T) {
	for _, v := range vectors() {
		t.Run(v.name, func(t *testing.T) { checkGolden(t, v.name, v.args) })
	}
}

var (
	reFlag    = regexp.MustCompile(`^-[a-z_]+(:[a-z])?$`)
	reNum     = regexp.MustCompile(`^-?[0-9]+(\.[0-9]{3})?$`)
	reFilter  = regexp.MustCompile(`^\[0:[0-9]+\]split=[0-9]+(\[s[0-9]\])+(;\[s[0-9]\]scale=[0-9]+:[0-9]+:flags=lanczos,setsar=1,format=yuvj420p\[o[0-9]\])+$`)
	reOutput  = regexp.MustCompile(`^file:/[A-Za-z0-9_./-]+/out[0-9]\.jpg$`)
	reMapName = regexp.MustCompile(`^\[o[0-9]\]$`)
	fixedVals = []string{"+genpts", "error", "file", "json", "mjpeg", "yuvj420p", probeLeadPackets, "packet=stream_index,pts,flags"}
)

func TestArgsInvariants(t *testing.T) {
	for _, v := range vectors() {
		t.Run(v.name, func(t *testing.T) {
			a := normaliseInput(v.args)
			must := func(pair ...string) {
				t.Helper()
				for i := 0; i+len(pair) <= len(a); i++ {
					if slices.Equal(a[i:i+len(pair)], pair) {
						return
					}
				}
				t.Errorf("missing %v in %q", pair, a)
			}
			must("-protocol_whitelist", "file")
			must("-v", "error")
			must("-i", goldenInput)
			var fw string
			for i, x := range a {
				if x == "-format_whitelist" && i+1 < len(a) {
					fw = a[i+1]
				}
			}
			if fw == "" {
				t.Fatalf("no -format_whitelist in %q", a)
			}
			for _, f := range strings.Split(fw, ",") {
				if !slices.Contains(mediaFormats, f) && !slices.Contains(imageFormats, f) {
					t.Errorf("format %q is not in the allowlists", f)
				}
			}
			for _, bad := range []string{"hls", "concat", "image2", "sdp", "rtsp", "rtp", "tcp", "http", "https", "tls", "crypto", "data", "subfile", "pipe", "ffconcat", "lavfi", "dash", "smoothstreaming", "image2pipe", "mpegts_ts", "svg_pipe", "ass", "srt"} {
				if slices.Contains(strings.Split(fw, ","), bad) {
					t.Errorf("dangerous demuxer %q in whitelist", bad)
				}
			}
			if v.kind == "image" {
				if a[0] != "-nostdin" {
					t.Errorf("image args must start with -nostdin: %q", a)
				}
			}
			// Exactly one -i and every element is vetted.
			inputs := 0
			for i, x := range a {
				switch {
				case x == "-i":
					inputs++
					if a[i+1] != goldenInput {
						t.Errorf("input is %q", a[i+1])
					}
				case reFlag.MatchString(x):
				case reNum.MatchString(x):
				case reFilter.MatchString(x):
				case reOutput.MatchString(x):
				case reMapName.MatchString(x):
				case x == goldenInput:
				case x == fw:
				case slices.Contains(fixedVals, x):
				default:
					t.Errorf("unvetted element %q at %d", x, i)
				}
				if strings.ContainsAny(x, "\x00\n\r") {
					t.Errorf("control character in %q", x)
				}
			}
			if inputs != 1 {
				t.Errorf("%d inputs", inputs)
			}
			// Every non-flag element after a flag that takes a file name must
			// be the vetted input/outputs; -y must only precede outputs.
			for i, x := range a {
				if x == "-y" && (i+1 >= len(a) || !reOutput.MatchString(a[i+1])) {
					t.Errorf("-y not followed by a vetted output: %q", a)
				}
			}
			// No element may be a protocol URL other than file:.
			for _, x := range a {
				if m := regexp.MustCompile(`^[a-z0-9]+:`).FindString(x); m != "" && m != "file:" && !strings.HasPrefix(x, "[") && !reNum.MatchString(x) && !reFlag.MatchString(x) {
					t.Errorf("non-file URL-looking element %q", x)
				}
			}
		})
	}
}

// TestSeekFormat checks formatSeconds, the only numeric text that comes from
// a request (frame_at_ms).
func TestSeekFormat(t *testing.T) {
	for ms, want := range map[int64]string{1: "0.001", 999: "0.999", 1000: "1.000", 1234: "1.234", 604800000: "604800.000"} {
		if got := formatSeconds(ms); got != want {
			t.Errorf("formatSeconds(%d) = %q, want %q", ms, got, want)
		}
	}
}

// TestNoShellNoStrayExec parses the package source and asserts that
// exec.Command* is called only in exec.go with the `bin` parameter, and that
// every call of run/toolVersion passes the configured binary paths.
func TestNoShellNoStrayExec(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parseGoFiles(fset, ".", func(name string) bool { return !strings.HasSuffix(name, "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cmdCalls, runCalls int
	cfgPath := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		return sel.Sel.Name == "FFmpegPath" || sel.Sel.Name == "FFprobePath"
	}
	for fname, f := range files {
		for _, imp := range f.Imports {
			switch strings.Trim(imp.Path.Value, `"`) {
			case "os/exec":
				if b := filepath.Base(fname); b != "exec.go" && b != "server.go" {
					t.Errorf("%s imports os/exec", fname)
				}
			case "plugin", "unsafe":
				t.Errorf("%s imports %s", fname, imp.Path.Value)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				x, _ := fn.X.(*ast.Ident)
				if x == nil {
					return true
				}
				switch {
				case x.Name == "exec" && strings.HasPrefix(fn.Sel.Name, "Command"):
					cmdCalls++
					if filepath.Base(fname) != "exec.go" {
						t.Errorf("%s: exec.%s outside exec.go", fname, fn.Sel.Name)
					}
					idx := 0
					if fn.Sel.Name == "CommandContext" {
						idx = 1
					}
					if id, ok := call.Args[idx].(*ast.Ident); !ok || id.Name != "bin" {
						t.Errorf("%s: exec.%s first program arg is not `bin`", fname, fn.Sel.Name)
					}
				case x.Name == "os" && (fn.Sel.Name == "StartProcess" || fn.Sel.Name == "Setenv"):
					t.Errorf("%s: os.%s", fname, fn.Sel.Name)
				case x.Name == "syscall" && (fn.Sel.Name == "Exec" || fn.Sel.Name == "ForkExec"):
					t.Errorf("%s: syscall.%s", fname, fn.Sel.Name)
				}
			case *ast.Ident:
				if fn.Name == "run" {
					runCalls++
					if len(call.Args) < 2 || (!cfgPath(call.Args[1]) && !isIdent(call.Args[1], "bin")) {
						t.Errorf("%s: run() called with a binary that is not a configured path", fset.Position(call.Pos()))
					}
				}
			}
			// s.toolVersion(ctx, <cfg path>)
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "toolVersion" {
				runCalls++
				if len(call.Args) != 2 || !cfgPath(call.Args[1]) {
					t.Errorf("toolVersion called with a non-configured binary at %s", fset.Position(call.Pos()))
				}
			}
			return true
		})
		// No string literal naming a shell or -c.
		ast.Inspect(f, func(n ast.Node) bool {
			bl, ok := n.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				return true
			}
			s, _ := strconv.Unquote(bl.Value)
			for _, bad := range []string{"/bin/sh", "/bin/bash", "bash", "sh -c", "cmd.exe"} {
				if s == bad {
					t.Errorf("%s: string literal %q", fset.Position(bl.Pos()), s)
				}
			}
			return true
		})
	}
	if cmdCalls != 1 {
		t.Errorf("exec.Command* called %d times, want exactly 1", cmdCalls)
	}
	if runCalls < 4 {
		t.Errorf("only %d run/toolVersion calls inspected; check the test", runCalls)
	}
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// TestCmdPackageNoExec: the mediavault-media command must not start processes
// itself.
func TestCmdPackageNoExec(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parseGoFiles(fset, filepath.Join("..", "..", "video", "cmd", "mediavault-media"), nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for fname, f := range files {
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "os/exec" {
				t.Errorf("%s imports os/exec", fname)
			}
		}
	}
}

// parseGoFiles parses the .go files in dir accepted by keep (all if nil),
// keyed by path. parser.ParseDir is deprecated; build tags do not matter for
// these source checks, so every file is parsed.
func parseGoFiles(fset *token.FileSet, dir string, keep func(name string) bool, mode parser.Mode) (map[string]*ast.File, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	files := map[string]*ast.File{}
	for _, name := range names {
		if keep != nil && !keep(filepath.Base(name)) {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, mode)
		if err != nil {
			return nil, err
		}
		files[name] = f
	}
	return files, nil
}
