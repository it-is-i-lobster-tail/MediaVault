package playback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func readImage(t *testing.T, fx *fixture, sess Session, key, ext string) (string, error) {
	t.Helper()
	f, _, err := fx.svc.SubtitleImage(context.Background(), sess, key, ext)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), nil
}

// TestSubtitleImagePGS: a PGS track of an HLS session is an image track,
// extracted once and then served from the cache; other names are 404.
func TestSubtitleImagePGS(t *testing.T) {
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	var pgs SubtitleTrack
	for _, st := range v.SubtitleTracks {
		if st.Key == "e4" {
			pgs = st
		} else if st.Image || st.ImageURL != "" {
			t.Errorf("text track %s is an image track", st.Key)
		}
	}
	if !pgs.Image || !strings.HasSuffix(pgs.ImageURL, "/subs/e4.sup") || pgs.ImageIndexURL != "" || pgs.Deliverable {
		t.Fatalf("pgs track: %+v", pgs)
	}
	sess := fx.row(v.ID)
	for range 2 {
		if b, err := readImage(t, fx, sess, "e4", ImageSup); err != nil || b != "PG fake sup" {
			t.Fatalf("sup: %q %v", b, err)
		}
	}
	reqs := fx.w.Counts().ImageReqs
	if len(reqs) != 1 || reqs[0].Stream == nil || *reqs[0].Stream != 4 || reqs[0].Root != "films" {
		t.Fatalf("worker asked %+v", reqs)
	}
	for _, c := range [][2]string{{"e4", ImageSub}, {"e4", ImageIdx}, {"e3", ImageSup}, {"e9", ImageSup}, {"../e4", ImageSup}} {
		if _, err := readImage(t, fx, sess, c[0], c[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s.%s: %v", c[0], c[1], err)
		}
	}
}

// TestSubtitleImageVobSubDirect: a VobSub track is offered in a direct
// session too, with its index.
func TestSubtitleImageVobSubDirect(t *testing.T) {
	fx := newFixture(t)
	p := directProbe()
	p.Subtitles = append(p.Subtitles, worker.SubtitleStream{Index: 3, Codec: "dvd_subtitle", Language: "en"})
	fx.setProbe(fx.directID, p)
	fx.w.ImageData, fx.w.ImageIndex = []byte("\x00\x00\x01\xbasub"), []byte("# VobSub index file\npalette: ...\n")
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID})
	if v.Mode != ModeDirect {
		t.Fatalf("mode %s", v.Mode)
	}
	var vob SubtitleTrack
	for _, st := range v.SubtitleTracks {
		if st.Key == "e3" {
			vob = st
		}
	}
	if !vob.Image || !strings.HasSuffix(vob.ImageURL, "/subs/e3.sub") || !strings.HasSuffix(vob.ImageIndexURL, "/subs/e3.idx") {
		t.Fatalf("vobsub track: %+v", vob)
	}
	sess := fx.row(v.ID)
	if b, err := readImage(t, fx, sess, "e3", ImageIdx); err != nil || b != string(fx.w.ImageIndex) {
		t.Fatalf("idx: %q %v", b, err)
	}
	if b, err := readImage(t, fx, sess, "e3", ImageSub); err != nil || b != string(fx.w.ImageData) {
		t.Fatalf("sub: %q %v", b, err)
	}
	if n := len(fx.w.Counts().ImageReqs); n != 1 {
		t.Fatalf("%d extractions for the pair, want 1", n)
	}
	if _, err := readImage(t, fx, sess, "e3", ImageSup); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sup of a vobsub track: %v", err)
	}
}

// TestSubtitleImagePreparing: an extraction slower than the prepare wait
// answers ErrPreparing and completes in the background; a format other
// than the track's is refused; a verdict on the file is remembered.
func TestSubtitleImagePreparing(t *testing.T) {
	fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = 20 * time.Millisecond })
	gate := make(chan struct{})
	fx.w.ImageGate = gate
	// The 20 ms are for the extraction. The session's keyframe index (a
	// worker call and a database write, longer than 20 ms on a remote
	// Postgres) may answer ErrPreparing too: let it finish and ask again.
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	v, err := fx.svc.Create(context.Background(), fx.alice, req)
	if errors.Is(err, ErrPreparing) {
		fx.drain()
		v, err = fx.svc.Create(context.Background(), fx.alice, req)
	}
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sess := fx.row(v.ID)
	if _, err := readImage(t, fx, sess, "e4", ImageSup); !errors.Is(err, ErrPreparing) {
		t.Fatalf("first: %v, want ErrPreparing", err)
	}
	if _, err := readImage(t, fx, sess, "e4", ImageSup); !errors.Is(err, ErrPreparing) {
		t.Fatalf("second: %v, want ErrPreparing", err)
	}
	close(gate)
	fx.drain()
	if b, err := readImage(t, fx, sess, "e4", ImageSup); err != nil || b != "PG fake sup" {
		t.Fatalf("after: %q %v", b, err)
	}
	if n := len(fx.w.Counts().ImageReqs); n != 1 {
		t.Fatalf("%d extractions, want 1", n)
	}

	// The worker's verdict on another file is remembered.
	fx2 := newFixture(t)
	sess2 := fx2.row(fx2.create(fx2.alice, CreateRequest{MediaFileID: fx2.hlsFileID}).ID)
	fx2.drain()
	fx2.w.SetErr(&worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeUnsupported, Message: "no"})
	for range 3 {
		var unsup *UnsupportedError
		if _, err := readImage(t, fx2, sess2, "e4", ImageSup); !errors.As(err, &unsup) {
			t.Fatalf("unsupported: %v", err)
		}
	}
	if n := len(fx2.w.Counts().ImageReqs); n != 1 {
		t.Fatalf("%d extractions of a refused track, want 1", n)
	}
}

// setProbe replaces the stored probe of a media file.
func (fx *fixture) setProbe(id string, p worker.ProbeResult) {
	fx.t.Helper()
	ctx := context.Background()
	b, err := json.Marshal(p)
	if err != nil {
		fx.t.Fatal(err)
	}
	d := p.DurationMS
	if err := fx.f.Store.Write(ctx, func(w *library.Writer) error {
		return w.SetProbeResult(ctx, id, library.ProbeData{Container: p.Container, DurationMs: &d, Probe: b})
	}); err != nil {
		fx.t.Fatal(err)
	}
}
