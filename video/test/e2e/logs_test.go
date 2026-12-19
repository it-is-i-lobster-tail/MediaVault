package e2e

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	playURLRE  = regexp.MustCompile(`/(play|dl)/[A-Za-z0-9_-]{8,}/[A-Za-z0-9_-]{20,}`)
	emailRE    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+\.[A-Za-z]{2,}`)
	urlQueryRE = regexp.MustCompile(`/[a-z0-9_/.-]+\?[a-z_]+=`)
)

type logSrc struct{ name, text, service string }

// logLines parses every non-blank line of s; a line that is not a JSON
// object is a problem and is skipped.
func logLines(s logSrc) (lines []string, objs []map[string]any, problems []string) {
	for i, line := range strings.Split(s.text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			problems = append(problems, fmt.Sprintf("%s log line %d is not a JSON object: %.100q", s.name, i, line))
			continue
		}
		lines, objs = append(lines, line), append(objs, m)
	}
	return
}

// shapeProblems: each line has time, level, msg, service and version as
// strings, service and version once, a *_ms key is a number, and nothing
// secret, no signed media URL, no query string and no email address is in
// it. Problems name the line's message, never a value.
func shapeProblems(s logSrc, secrets map[string]string) []string {
	lines, objs, problems := logLines(s)
	for i, m := range objs {
		line, msg := lines[i], fmt.Sprint(m["msg"])
		for _, k := range []string{"time", "level", "msg", "service", "version"} {
			if _, ok := m[k].(string); !ok {
				problems = append(problems, fmt.Sprintf("%s log line (%q): no string %q", s.name, msg, k))
			}
		}
		if m["service"] != s.service {
			problems = append(problems, fmt.Sprintf("%s log line (%q): service = %v, want %s", s.name, msg, m["service"], s.service))
		}
		// slog writes a repeated key twice; a reader keeps one of them.
		for _, k := range []string{"service", "version"} {
			if strings.Count(line, `"`+k+`":`) > 1 {
				problems = append(problems, fmt.Sprintf("%s log line (%q): %s written twice", s.name, msg, k))
			}
		}
		for k, v := range m {
			if _, ok := v.(float64); !ok && strings.HasSuffix(k, "_ms") {
				problems = append(problems, fmt.Sprintf("%s log line (%q): %s is %T, want a number", s.name, msg, k, v))
			}
		}
		if strings.Contains(msg, "NO ADMIN EXISTS") {
			continue // the setup code's own line, by design
		}
		if playURLRE.MatchString(line) {
			problems = append(problems, fmt.Sprintf("%s log line (%q): a signed media URL path", s.name, msg))
		}
		if queryValueRE.MatchString(line) || urlQueryRE.MatchString(line) {
			problems = append(problems, fmt.Sprintf("%s log line (%q): a URL query string", s.name, msg))
		}
		for _, e := range emailRE.FindAllString(line, -1) {
			if e != "mediavault@example.com" { // the configured sender, not a person
				problems = append(problems, fmt.Sprintf("%s log line (%q): an email address", s.name, msg))
			}
		}
		for v, label := range secrets {
			if len(v) >= 8 && strings.Contains(line, v) {
				problems = append(problems, fmt.Sprintf("%s log line (%q): a secret (%s)", s.name, msg, label))
			}
		}
	}
	return problems
}

// typeProblems: one key is one JSON type, and one spelling, in every line
// of every binary (a log system indexes by key).
func typeProblems(srcs []logSrc) []string {
	types := map[string]map[string]bool{}
	spell := map[string]map[string]bool{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		if m, ok := v.(map[string]any); ok {
			for k, e := range m {
				walk(prefix+"."+k, e)
			}
			return
		}
		kind := "null"
		switch v.(type) {
		case string:
			kind = "string"
		case float64:
			kind = "number"
		case bool:
			kind = "bool"
		case []any:
			kind = "array"
		}
		if types[prefix] == nil {
			types[prefix] = map[string]bool{}
		}
		types[prefix][kind] = true
	}
	for _, s := range srcs {
		_, objs, _ := logLines(s)
		for _, m := range objs {
			for k, v := range m {
				walk(k, v)
				if spell["err"] == nil {
					spell["err"] = map[string]bool{}
				}
				if k == "err" || k == "error" {
					spell["err"][k] = true
				}
			}
		}
	}
	var problems []string
	for k, ts := range types {
		if len(ts) > 1 {
			var l []string
			for x := range ts {
				l = append(l, x)
			}
			sort.Strings(l)
			problems = append(problems, "a log key of several JSON types: "+k+": "+strings.Join(l, ", "))
		}
	}
	if len(spell["err"]) > 1 {
		problems = append(problems, `an error is logged under both "err" and "error"`)
	}
	sort.Strings(problems)
	return problems
}

// privacyProblems: no path under a media root and no library file or
// folder name in a line (a title is the user's data).
func privacyProblems(s logSrc, roots, names []string) []string {
	lines, objs, _ := logLines(s)
	var problems []string
	for i, m := range objs {
		msg := fmt.Sprint(m["msg"])
		for _, r := range roots {
			if r != "" && strings.Contains(lines[i], r) {
				problems = append(problems, fmt.Sprintf("%s log line (%q): a path under a media root", s.name, msg))
			}
		}
		for _, n := range names {
			if strings.Contains(lines[i], n) {
				problems = append(problems, fmt.Sprintf("%s log line (%q): a library file or folder name", s.name, msg))
				break
			}
		}
	}
	return problems
}

// unique collapses repeated problems, counting them.
func unique(problems []string) []string {
	n := map[string]int{}
	for _, p := range problems {
		n[p]++
	}
	var out []string
	for p, c := range n {
		out = append(out, fmt.Sprintf("%s (x%d)", p, c))
	}
	sort.Strings(out)
	return out
}

// stepLogShape checks the lines every binary wrote over the whole run, the
// lines a log system will ingest later: one JSON object each, with time,
// level, msg, service and version; durations as numbers named *_ms; no
// secret, signed media URL, query string or email address. With
// E2E_LOG_STRICT=1 it also fails on what still breaks the logging rules:
// the library's file names and paths in the worker's lines, a key with two
// JSON types or two spellings. E2E_LOG_DUMP=dir writes the logs there.
func stepLogShape(t *testing.T, st *stack) {
	srcs := []logSrc{
		{"server", st.allServerLogs(), "mediavault"},
		{"worker", st.allWorkerLogs(), "mediavault-media"},
	}
	if d := os.Getenv("E2E_LOG_DUMP"); d != "" {
		for _, s := range srcs {
			_ = os.WriteFile(filepath.Join(d, s.name+".log"), []byte(s.text), 0o600)
		}
	}
	st.mu.Lock()
	secrets := map[string]string{}
	for v, l := range st.secrets {
		secrets[v] = l
	}
	st.mu.Unlock()
	total := 0
	var problems []string
	for _, s := range srcs {
		l, _, _ := logLines(s)
		total += len(l)
		problems = append(problems, shapeProblems(s, secrets)...)
	}
	if total < 50 {
		t.Fatalf("only %d log lines: the checks would prove nothing", total)
	}
	for _, p := range unique(problems) {
		t.Error(p)
	}
	if os.Getenv("E2E_LOG_STRICT") == "" {
		return
	}
	var names []string
	_ = filepath.WalkDir(fxDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == fxDir {
			return nil
		}
		n := d.Name()
		if !d.IsDir() {
			n = strings.TrimSuffix(n, filepath.Ext(n))
		}
		if len(n) >= 8 {
			names = append(names, n)
		}
		return nil
	})
	var strict []string
	for _, s := range srcs {
		strict = append(strict, privacyProblems(s, nil, names)...)
	}
	strict = append(strict, typeProblems(srcs)...)
	for _, p := range unique(strict) {
		t.Error(p)
	}
}
