package edgetest

import (
	"crypto/rand"
	"os"
	"path/filepath"
)

// Fixture is one title of the fixture library: a generated title and a
// random 64-byte plaintext marker that is the file's whole content. The
// disk gate looks for both on the edge; finding either there fails it.
type Fixture struct {
	Title  string
	Marker []byte
	Path   string // under the core's import root (MediaDir)
}

// words make titles that no other test text holds, so a match on the
// edge's disk can only come from the fixture.
var words = []string{"Amber", "Basalt", "Cinder", "Drift", "Ember", "Fjord", "Glacier", "Heron", "Isthmus", "Juniper", "Kestrel", "Lantern"}

// Fixtures writes n fixtures into the core's import root.
func (h *Harness) Fixtures(n int) []Fixture {
	h.t.Helper()
	out := make([]Fixture, n)
	for i := range out {
		f := &out[i]
		f.Marker = make([]byte, 64)
		_, _ = rand.Read(f.Marker)
		f.Title = words[int(f.Marker[0])%len(words)] + " " + words[int(f.Marker[1])%len(words)] + " " + randHex(4)
		f.Path = filepath.Join(h.MediaDir, f.Title+".mkv")
		if err := os.WriteFile(f.Path, f.Marker, 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
	return out
}

// PublishFixtures will import the fixtures into a library and publish
// them as committed blobs in the origin store, returning the library id.
// It cannot yet: the core has no origin store setting (MV-162, MV-193)
// and nothing publishes into one (MV-41, then the import scans MV-241,
// MV-248 and video's). Faking it would let the gates pass on nothing.
func (h *Harness) PublishFixtures(_ []Fixture) string {
	h.t.Helper()
	h.t.Fatal("edgetest: PublishFixtures needs the origin store and publish (MV-162, MV-193, MV-41)")
	return ""
}
