package ctl

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// specOperations scans api/cuemarkd.yaml line by line (no YAML parser in the
// standard library). It relies only on the spec's two-space indentation:
// paths at 2, methods at 4, operation keys at 6.
func specOperations(t *testing.T) map[string]operation {
	t.Helper()
	f, err := os.Open("../../api/cuemarkd.yaml")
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
			case trim == "x-cuemarkd-admin: true":
				cur.class = classAdmin
			case trim == "requestBody:":
				cur.body = true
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
	spec := specOperations(t)
	if len(spec) < 40 {
		t.Fatalf("scanned only %d operations; scanner out of date?", len(spec))
	}
	table := map[string]operation{}
	for _, op := range operations {
		if _, dup := table[op.id]; dup {
			t.Errorf("%s listed twice", op.id)
		}
		table[op.id] = op
	}
	for id, s := range spec {
		op, ok := table[id]
		if !ok {
			t.Errorf("spec operation %s (%s %s, %s) missing from the table", id, s.method, s.path, s.class)
			continue
		}
		if op.method != s.method || op.path != s.path || op.class != s.class || op.body != s.body {
			t.Errorf("%s: table has %s %s %s body=%v, spec has %s %s %s body=%v",
				id, op.method, op.path, op.class, op.body, s.method, s.path, s.class, s.body)
		}
	}
	for id := range table {
		if _, ok := spec[id]; !ok {
			t.Errorf("table operation %s is not in the spec", id)
		}
	}
}
