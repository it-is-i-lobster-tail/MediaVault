package naming

import "testing"

// TestPlainYearTail: a release word inside a title written "Title (Year)"
// does not end the title (CueMark API note 18); release names keep their
// reading.
func TestPlainYearTail(t *testing.T) {
	for _, c := range []struct {
		in    string
		title string
		year  int
	}{
		{"Old DivX (2001)", "Old DivX", 2001},
		{"Web VP9 (2019)", "Web VP9", 2019},
		{"The Odyssey Remux (2026)", "The Odyssey Remux", 2026},
		{"The Odyssey Original (2026)", "The Odyssey Original", 2026},
		{"Movie BluRay x264 (2010)", "Movie", 0},
		{"Movie 1080p (2010)", "Movie", 0},
		{"The.Matrix.1999.1080p.BluRay.x264-GROUP", "The Matrix", 1999},
		{"Heat (1995) [imdbid-tt0113277]", "Heat", 1995},
	} {
		got := CleanTitle(c.in)
		if got.Title != c.title || got.Year != c.year {
			t.Errorf("%q: %q %d, want %q %d", c.in, got.Title, got.Year, c.title, c.year)
		}
	}
}
