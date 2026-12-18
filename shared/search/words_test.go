package search

import (
	"slices"
	"testing"
)

func TestTerms(t *testing.T) {
	got := Terms("Amélie — the CAFÉ's Œuvre, part2 (Ærø) éte")
	want := []string{"amelie", "the", "cafe", "s", "œuvre", "part2", "æro", "ete"}
	if !slices.Equal(got, want) {
		t.Errorf("Terms = %q, want %q", got, want)
	}
	// Decomposed text (as macOS and iOS write it) folds like composed text.
	if got := Terms("Cafe\u0301 Zu\u0308rich"); !slices.Equal(got, []string{"cafe", "zurich"}) {
		t.Errorf("decomposed: %q", got)
	}
}
