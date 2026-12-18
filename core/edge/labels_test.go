package edge

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestLabelsAreDistinct: no label repeats or begins another, so no MAC
// input of one purpose can be read as one of another.
func TestLabelsAreDistinct(t *testing.T) {
	for i, a := range labels {
		for j, b := range labels {
			if i != j && strings.HasPrefix(a, b) {
				t.Errorf("label %q repeats or begins with %q", a, b)
			}
		}
	}
	src, err := os.ReadFile("labels.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(regexp.MustCompile(`(?m)^\s+label\w+\s+= "`).FindAll(src, -1)); n != len(labels) {
		t.Errorf("labels.go declares %d labels and lists %d; list every label", n, len(labels))
	}
}
