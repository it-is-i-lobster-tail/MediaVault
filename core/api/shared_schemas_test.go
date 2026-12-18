package coreapi

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The delivery contract is written once and copied into each spec, because
// each is generated alone. A copy edited on its own would give one app a
// different shape of the same answer, so every copy must stay identical.
var (
	specFiles = []string{
		"core.yaml",
		filepath.Join("..", "..", "video", "api", "video.yaml"),
		filepath.Join("..", "..", "shared", "audiocore", "api", "audio.yaml"),
	}
	sharedComponents = map[string][]string{
		"schemas":    {"ObjectKind", "ObjectRef", "CoreStream", "MediaDeliveryKind", "MediaDelivery", "PublicationState", "PublicationStatus"},
		"parameters": {"Deliveries"},
		"examples":   {"DeliveryVaultTrack", "DeliveryNativeTrack", "DeliveryPodcastEpisode", "DeliveryNotAccepted", "DeliveryUnavailableHere"},
	}
)

// component returns the text of components.<section>.<name> in a spec:
// its key line and every line under it, trailing blank lines dropped. The
// three specs nest components the same way (two spaces a level), so equal
// text is an equal definition, byte for byte.
func component(spec, section, name string) (string, bool) {
	lines := strings.Split(spec, "\n")
	inComponents, inSection := false, false
	for i, l := range lines {
		switch {
		case l == "components:":
			inComponents = true
		case inComponents && l != "" && !strings.HasPrefix(l, " "):
			return "", false
		case inComponents && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   "):
			inSection = l == "  "+section+":"
		case inSection && l == "    "+name+":":
			end := i + 1
			for end < len(lines) && (strings.TrimSpace(lines[end]) == "" || strings.HasPrefix(lines[end], "     ")) {
				end++
			}
			for end > i+1 && strings.TrimSpace(lines[end-1]) == "" {
				end--
			}
			return strings.Join(lines[i:end], "\n"), true
		}
	}
	return "", false
}

func readSpecs(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range specFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = string(b)
	}
	return out
}

// differing returns the shared components whose copies differ or are
// missing.
func differing(specs map[string]string) []string {
	var out []string
	for section, names := range sharedComponents {
		for _, name := range names {
			var first string
			for i, f := range specFiles {
				got, ok := component(specs[f], section, name)
				switch {
				case !ok:
					out = append(out, section+"."+name+" missing from "+f)
				case i == 0:
					first = got
				case got != first:
					out = append(out, section+"."+name+" in "+f+" differs from "+specFiles[0])
				}
			}
		}
	}
	return out
}

func TestSharedDeliveryComponentsAreIdentical(t *testing.T) {
	for _, d := range differing(readSpecs(t)) {
		t.Error(d)
	}
}

// TestSharedComponentEditIsCaught proves the comparison sees a one-word edit
// in any single copy of any shared component.
func TestSharedComponentEditIsCaught(t *testing.T) {
	specs := readSpecs(t)
	for section, names := range sharedComponents {
		for _, name := range names {
			for _, f := range specFiles {
				text, ok := component(specs[f], section, name)
				if !ok {
					t.Fatalf("%s.%s missing from %s", section, name, f)
				}
				lines := strings.Split(text, "\n")
				edited := strings.Join(append(lines[:len(lines)-1:len(lines)-1], lines[len(lines)-1]+"x"), "\n")
				changed := map[string]string{}
				for k, v := range specs {
					changed[k] = v
				}
				changed[f] = strings.Replace(specs[f], text, edited, 1)
				if len(differing(changed)) == 0 {
					t.Errorf("an edit of %s.%s in %s alone went unnoticed", section, name, f)
				}
			}
		}
	}
}

// TestNoHandlerAnswersCoreStream: core_stream is in the contract ahead of
// the native lane, and until that lane serves streams no handler may hand
// one out. The native lane replaces this test with its own.
func TestNoHandlerAnswersCoreStream(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == "testdata" || (strings.HasPrefix(n, ".") && path != root) {
				return filepath.SkipDir
			}
			return nil
		}
		// Generated code declares the enum; only hand-written code answers.
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".gen.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(b)
		for _, use := range []string{"MediaDeliveryKindCoreStream", `"core_stream"`} {
			if strings.Contains(src, use) {
				t.Errorf("%s uses %s: no handler answers core_stream before the native lane", path, use)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pathItem returns the text of one path item of a spec.
func pathItem(spec, path string) string {
	_, rest, ok := strings.Cut(spec, "\n  "+path+":\n")
	if !ok {
		return ""
	}
	if i := strings.Index(rest, "\n  /"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// TestDeliveryDecisionFixtures: every row of the delivery decision (hybrid
// H2: which answer a request for an original gets) has a fixture the specs
// carry, and the operations that answer a delivery show them.
func TestDeliveryDecisionFixtures(t *testing.T) {
	specs := readSpecs(t)
	rows := []struct {
		row, example string
		holds        []string
	}{
		{"vault item", "DeliveryVaultTrack", []string{"kind: object", "kind: original"}},
		{"native item with a committed publication", "DeliveryVaultTrack", []string{"native one with a committed publication"}},
		{"native, no publication, client lists core_stream, direct", "DeliveryNativeTrack", []string{"kind: core_stream", "/core/v1/streams/"}},
		{"native, no publication, object-only client", "DeliveryNotAccepted", []string{"status: 422", "code: delivery_not_accepted", "required: core_stream"}},
		{"native, no publication, through the edge", "DeliveryUnavailableHere", []string{"status: 409", "code: delivery_unavailable_here"}},
		{"managed podcast episode", "DeliveryPodcastEpisode", []string{"kind: object", "kind: podcast"}},
	}
	for _, r := range rows {
		text, ok := component(specs[specFiles[0]], "examples", r.example)
		if !ok {
			t.Fatalf("%s: no example %s", r.row, r.example)
		}
		for _, h := range r.holds {
			if !strings.Contains(text, h) {
				t.Errorf("%s: example %s lacks %q", r.row, r.example, h)
			}
		}
	}
	// The operations that hand out an original: each lists the header, the
	// refusals and the existing media_unavailable (a native source that is
	// gone, or native reads switched off).
	ops := []struct{ file, path string }{
		{specFiles[1], "/playback/sessions"},
		{specFiles[2], "/music/tracks/{id}/delivery"},
		{specFiles[2], "/tracks/{id}/delivery"},
	}
	for _, o := range ops {
		item := pathItem(specs[o.file], o.path)
		for _, want := range []string{"parameters/Deliveries", "examples/DeliveryNotAccepted", "examples/DeliveryUnavailableHere", "media_unavailable"} {
			alias := map[string]string{"examples/DeliveryNotAccepted": "responses/DeliveryNotAccepted", "media_unavailable": "responses/DeliveryMediaUnavailable"}[want]
			if !strings.Contains(item, want) && (alias == "" || !strings.Contains(item, alias)) {
				t.Errorf("%s %s: no %s", o.file, o.path, want)
			}
		}
	}
	// Podcasts are always vault: their resolve route takes the header but
	// has no native answer.
	ep := pathItem(specs[specFiles[2]], "/episodes/{id}/delivery")
	if !strings.Contains(ep, "parameters/Deliveries") || !strings.Contains(ep, "responses/DeliveryMediaUnavailable") {
		t.Error("getEpisodeDelivery: lacks the Deliveries parameter or media_unavailable")
	}
	for _, native := range []string{"PublicationPreparing", "DeliveryNotAccepted", "delivery_unavailable_here", "'202'", "'422'"} {
		if strings.Contains(ep, native) {
			t.Errorf("getEpisodeDelivery: %s, but podcasts are never native", native)
		}
	}
}
