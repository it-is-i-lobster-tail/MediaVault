package ctl

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// specOperations scans api/video.yaml line by line (no YAML parser in the
// standard library). It relies only on the spec's two-space indentation:
// paths at 2, methods at 4, operation keys at 6.
func specOperations(t *testing.T, file string) map[string]operation {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ops := map[string]operation{}
	var path string
	var cur *operation
	flush := func() {
		if cur != nil && cur.id != "" {
			ops[cur.id] = *cur
		}
		cur = nil
	}
	inPaths := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		trim := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case trim == "" || strings.HasPrefix(trim, "#"):
		case indent == 0:
			flush()
			inPaths = trim == "paths:"
		case !inPaths:
		case indent == 2 && strings.HasPrefix(trim, "/"):
			flush()
			path = strings.TrimSuffix(trim, ":")
		case indent == 4:
			flush()
			if m := strings.TrimSuffix(trim, ":"); strings.Contains("get put post patch delete", m) && m != trim {
				cur = &operation{method: strings.ToUpper(m), path: path, class: classUser}
			}
		case cur != nil && indent == 6:
			switch {
			case strings.HasPrefix(trim, "operationId:"):
				cur.id = strings.TrimSpace(strings.TrimPrefix(trim, "operationId:"))
			case trim == "security: []":
				cur.class = classPublic
			case trim == "x-mediavault-admin: true":
				cur.class = classAdmin
			case trim == "requestBody:":
				cur.body = true
			case trim == "tags: [edge]":
				// Served on the edge's objects name, not under the
				// API's base: not a route `check access` can walk.
				cur.id, cur = "", nil
			}
		case cur != nil && indent == 8 && trim == "- adminAuth: []":
			cur.class = classAdmin
		}
	}
	flush()
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return ops
}

func TestOperationsMatchSpec(t *testing.T) {
	for _, c := range []struct {
		file  string
		table []operation
		min   int
	}{
		{"../../api/video.yaml", videoOperations, 40},
		{"../../../core/api/core.yaml", coreOperations, 20},
	} {
		spec := specOperations(t, c.file)
		if len(spec) < c.min {
			t.Fatalf("%s: scanned only %d operations; scanner out of date?", c.file, len(spec))
		}
		table := map[string]operation{}
		for _, op := range c.table {
			if _, dup := table[op.id]; dup {
				t.Errorf("%s listed twice", op.id)
			}
			table[op.id] = op
		}
		for id, s := range spec {
			op, ok := table[id]
			if !ok {
				t.Errorf("%s: spec operation %s (%s %s, %s) missing from the table", c.file, id, s.method, s.path, s.class)
				continue
			}
			if op.method != s.method || op.path != s.path || op.class != s.class || op.body != s.body {
				t.Errorf("%s: table has %s %s %s body=%v, spec has %s %s %s body=%v",
					id, op.method, op.path, op.class, op.body, s.method, s.path, s.class, s.body)
			}
		}
		for id := range table {
			if _, ok := spec[id]; !ok {
				t.Errorf("table operation %s is not in %s", id, c.file)
			}
		}
	}
}

// TestSharingChecksCoverSharingRoutes: a library or share route added to
// the core table without a signed-in user's expectation would be checked
// only for anonymous callers, which says nothing about whose library a
// user sees.
func TestSharingChecksCoverSharingRoutes(t *testing.T) {
	checked := map[string]bool{}
	for _, c := range sharingChecks {
		if _, ok := coreOperation(c.id); !ok {
			t.Errorf("sharing check %s is not a core operation", c.id)
		}
		checked[c.id] = true
	}
	for _, op := range coreOperations {
		for _, p := range []string{"/libraries", "/shares", "/share-recipients", "/me/access", "/me/shared-with-me"} {
			if (op.path == p || strings.HasPrefix(op.path, p+"/")) && !checked[op.id] {
				t.Errorf("%s (%s %s) has no sharing check", op.id, op.method, op.path)
			}
		}
	}
}
