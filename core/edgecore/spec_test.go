package edgecore

import (
	"os"
	"strings"
	"testing"
)

// TestPolicySchemasAreOne: the policy schemas live in both specs (the
// Swift generator cannot follow a reference into another file), so the
// two copies must stay one text.
func TestPolicySchemasAreOne(t *testing.T) {
	const from = "    # ---------------------------------------------- edge policy (shared)\n"
	const to = "    # ---------------------------------------------- end of edge policy\n"
	block := func(file string) string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		i, j := strings.Index(s, from), strings.Index(s, to)
		if i < 0 || j < i || strings.Count(s, from) != 1 {
			t.Fatalf("%s: no single shared policy block", file)
		}
		return s[i:j]
	}
	edge, core := block("../api/edge.yaml"), block("../api/core.yaml")
	if edge != core {
		t.Fatal("the edge policy schemas differ between edge.yaml and core.yaml")
	}
	if !strings.Contains(edge, "    EdgePolicy:\n") {
		t.Fatal("the shared block holds no EdgePolicy")
	}
}
