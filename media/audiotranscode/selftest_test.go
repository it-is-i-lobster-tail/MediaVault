package audiotranscode

import (
	"context"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/mediatest"
)

// The startup self-test passes for every default row and reports a row the
// ffmpeg cannot produce.
func TestRealSelfTest(t *testing.T) {
	bin, probe := mediatest.Tools(t)
	r, e := NewFFmpeg(context.Background(), bin, probe)
	if e != nil {
		t.Fatal(e)
	}
	enc, _ := LookupEncoder("")
	ll, _ := LookupLossless("")
	if e := selfTest(context.Background(), r, &enc, &ll); e != nil {
		t.Fatalf("defaults: %v", e)
	}
	for _, id := range []string{"aac", "opus-ogg", "opus-caf"} {
		row, _ := LookupEncoder(id)
		t.Logf("%s: %v", id, selfTest(context.Background(), r, &row, nil))
	}
	fl, _ := LookupLossless("flac")
	if e := selfTest(context.Background(), r, &enc, &fl); e != nil {
		t.Fatalf("native flac: %v", e)
	}
	bad := Encoder{ID: "bogus", Codec: "opus", Encoder: "libopus", Container: "m4a", probe: "mov", Ext: "m4a", Muxer: "nonexistent", MinBPS: 6000}
	if selfTest(context.Background(), r, &bad, nil) == nil {
		t.Fatal("a broken row passed the self-test")
	}
}
