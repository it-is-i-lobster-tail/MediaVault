package mediaworker

import (
	"slices"
	"strings"
	"testing"
)

// TestArgsToolCheckGolden: the start-up check's argument lists are fixed.
func TestArgsToolCheckGolden(t *testing.T) {
	for _, k := range componentKinds {
		t.Run(k.kind, func(t *testing.T) { checkGolden(t, "tools_list_"+k.kind, componentListArgs(k.kind)) })
	}
	t.Run("charset", func(t *testing.T) { checkGolden(t, "tools_charset_check", charsetCheckArgs()) })
}

// TestRequiredComponentsKnownKinds: every required component names a kind
// the check lists, and phase 2's pieces are among them.
func TestRequiredComponentsKnownKinds(t *testing.T) {
	kinds := map[string]bool{}
	for _, k := range componentKinds {
		kinds[k.kind] = true
	}
	var have []string
	for _, c := range requiredComponents {
		if !kinds[c.kind] {
			t.Errorf("%s %s: kind not listed by the check", c.kind, c.name)
		}
		have = append(have, c.kind+":"+c.name)
	}
	for _, want := range []string{"muxers:segment", "muxers:mp4", "encoders:aac", "encoders:eac3", "encoders:flac", "filters:atrim",
		"filters:aresample", "filters:aformat", "filters:anullsrc", "filters:asetpts", "filters:amix",
		"decoders:subrip", "decoders:ass", "decoders:webvtt", "encoders:webvtt", "muxers:webvtt", "muxers:framecrc",
		"encoders:libx264", "filters:scale", "filters:format", "filters:setsar", "filters:setpts", "filters:trim", "filters:bwdif",
		"filters:crop"} {
		if !slices.Contains(have, want) {
			t.Errorf("%s not checked at start-up", want)
		}
	}
}

// TestToolCheckReportsEachMissingPiece: an ffmpeg build lacking pieces is
// refused with one error line per piece.
func TestToolCheckReportsEachMissingPiece(t *testing.T) {
	needTools(t)
	dir := t.TempDir()
	// A build whose listings lack the segment muxer and the eac3 encoder.
	ffm := fakeFFmpeg(t, dir, "exit 1")
	wrapped := fakeBin(t, dir, "ffmpeg-minimal", `
case "$*" in
  *-muxers*) `+ffm+` "$@" | grep -v ' segment ';;
  *-encoders*) `+ffm+` "$@" | grep -v ' eac3 ';;
  *) exec `+ffm+` "$@";;
esac
`)
	base := t.TempDir()
	_, err := New(t.Context(), Config{Roots: map[string]string{"films": base}, ScratchDir: t.TempDir(), ScratchOnDisk: true, FFmpegPath: wrapped})
	if err == nil {
		t.Fatal("ffmpeg without the segment muxer and the eac3 encoder accepted")
	}
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("not one error per piece: %v", err)
	}
	var lines []string
	for _, e := range j.Unwrap() {
		lines = append(lines, e.Error())
		var te *ToolError
		if !asToolError(e, &te) {
			t.Errorf("%v is not a ToolError", e)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0]+lines[1], "segment muxer") || !strings.Contains(lines[0]+lines[1], "eac3 encoder") {
		t.Errorf("want one line each for the segment muxer and the eac3 encoder, got %q", lines)
	}
}

func asToolError(err error, te **ToolError) bool {
	t, ok := err.(*ToolError)
	*te = t
	return ok
}
