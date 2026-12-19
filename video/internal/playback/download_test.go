package playback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// dlFixture is a fixture with downloads on and its events recorded.
type dlFixture struct {
	*fixture
	dlMu   sync.Mutex
	dlEvts []DownloadEvent
}

func newDLFixture(t *testing.T, edit func(*Deps)) *dlFixture {
	t.Helper()
	fx := newFixtureWith(t, func(d *Deps) {
		d.Downloads = DownloadSettings{Enabled: true, Levels: DownloadLevels, LossyHDR: true, MaxPerDevice: 5, Lifetime: 48 * time.Hour}
		d.PrepareWait = 2 * time.Second
		if edit != nil {
			edit(d)
		}
	})
	dx := &dlFixture{fixture: fx}
	fx.svc.OnDownloadChanged(func(e DownloadEvent) { dx.dlMu.Lock(); dx.dlEvts = append(dx.dlEvts, e); dx.dlMu.Unlock() })
	return dx
}

func (dx *dlFixture) events() []DownloadEvent {
	dx.dlMu.Lock()
	defer dx.dlMu.Unlock()
	return slices.Clone(dx.dlEvts)
}

func (dx *dlFixture) createDL(p auth.Principal, req DownloadRequest) Download {
	dx.t.Helper()
	if req.ItemID == "" {
		req.ItemID = dx.f.MatrixID
	}
	if req.MediaFileID == "" {
		req.MediaFileID = dx.hlsFileID
	}
	if req.Choice.Level == "" {
		req.Choice.Level = LevelHighest
	}
	if req.Capabilities.VideoCodecs == nil {
		req.Capabilities = appleTVCaps()
	}
	d, err := dx.svc.CreateDownload(context.Background(), p, req)
	if err != nil {
		dx.t.Fatalf("create download: %v", err)
	}
	return d
}

// splitDL splits a download URL into id and token.
func splitDL(t *testing.T, url string) (string, string) {
	t.Helper()
	rest, ok := strings.CutPrefix(url, DownloadPathPrefix)
	if !ok {
		t.Fatalf("not a download url: %q", url)
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) != 3 || parts[2] != "hls/master.m3u8" {
		t.Fatalf("download url %q", url)
	}
	return parts[0], parts[1]
}

func (dx *dlFixture) resolve(url string) (Session, error) {
	dx.t.Helper()
	id, tok := splitDL(dx.t, url)
	return dx.svc.ResolveDownload(context.Background(), id, tok)
}

func TestDownloadCreateReady(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{})
	if d.State != DownloadReady || d.Level != LevelHighest || d.AudioMode != AudioLossless || d.DynamicRange != RangeSource {
		t.Fatalf("grant %+v", d)
	}
	id, tok := splitDL(t, d.URL)
	if id != d.ID || len(tok) != 43 {
		t.Fatalf("url %q", d.URL)
	}
	if want := dx.clock.Now().Add(48 * time.Hour).UnixMilli(); d.ExpiresAt != want {
		t.Errorf("expires %d, want %d", d.ExpiresAt, want)
	}
	if d.TotalSegments == nil || *d.TotalSegments != 100 || d.EncodedSegments == nil || *d.EncodedSegments != 100 {
		t.Errorf("segments %v / %v", d.EncodedSegments, d.TotalSegments)
	}
	if d.EstimatedBytes <= 0 || d.DurationMs != 600_000 || d.Part.Count != 2 && d.Part.Count != 1 {
		t.Errorf("estimate %d duration %d part %+v", d.EstimatedBytes, d.DurationMs, d.Part)
	}
	// Both audio streams, the default one selected; text and image
	// subtitles with URLs under the grant's path.
	if len(d.AudioTracks) != 2 || !d.AudioTracks[0].Selected || d.AudioTracks[1].Selected {
		t.Errorf("audio %+v", d.AudioTracks)
	}
	base := strings.TrimSuffix(d.URL, "hls/master.m3u8")
	var sawText, sawImage bool
	for _, st := range d.SubtitleTracks {
		switch {
		case st.Image:
			sawImage = st.ImageURL == base+"subs/"+st.Key+".sup"
		case st.Deliverable:
			sawText = st.URL == base+"subs/"+st.Key+".vtt"
		default:
			t.Errorf("track %s is neither text nor image", st.Key)
		}
	}
	if !sawText || !sawImage {
		t.Errorf("subtitles %+v", d.SubtitleTracks)
	}
	if ev := dx.events(); len(ev) != 1 || ev[0].State != DownloadReady || ev[0].DownloadID != d.ID || ev[0].DeviceID != dx.alice.DeviceID {
		t.Errorf("events %+v", ev)
	}
	// Getting it changes nothing and returns the same URL.
	g, err := dx.svc.GetDownload(ctx, dx.alice, d.ID)
	if err != nil || g.URL != d.URL || g.State != DownloadReady {
		t.Fatalf("get: %+v %v", g, err)
	}

	// The grant serves its media through the play route's methods.
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	master, err := dx.svc.MasterPlaylist(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	m := string(master)
	if strings.Count(m, "TYPE=AUDIO,GROUP-ID=\"audio\"") != 2 || !strings.Contains(m, "TYPE=SUBTITLES") || strings.Count(m, "#EXT-X-STREAM-INF") != 1 {
		t.Errorf("master:\n%s", m)
	}
	mp, err := dx.svc.MediaPlaylist(ctx, sess, VideoRendition)
	if err != nil || strings.Count(string(mp), "#EXTINF") != 100 {
		t.Fatalf("media playlist %v:\n%s", err, mp)
	}
	body, _, err := dx.svc.Segment(ctx, sess, AudioRendition(2), 7)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	reqs := dx.w.Counts().CreatedReqs
	last := reqs[len(reqs)-1]
	if !last.Download || last.Group != d.ID || last.Audio == nil || last.Audio.Mode != worker.HLSAudioEAC3 {
		t.Errorf("job request %+v", last)
	}
	if !slices.Equal(last.SegmentStartsMS, sess.Plan.Segments.StartsMS) {
		t.Error("job cut points differ from the stored plan")
	}
	vtt, err := dx.svc.SubtitleVTT(ctx, sess, "e3")
	if err != nil || !strings.HasPrefix(string(vtt), "WEBVTT") {
		t.Errorf("vtt %q %v", vtt, err)
	}
	// Nothing of a play session was touched.
	if ev := dx.playEvents(); len(ev) != 0 {
		t.Errorf("playback events %+v", ev)
	}
	if _, _, _, ok := dx.userData(dx.alice.UserID, dx.f.MatrixID); ok {
		t.Error("a grant wrote user data")
	}
}

// TestDownloadStablePlan: the cut points are stored with the grant, so a
// keyframe index that changes later (a rebuild) and a restarted service
// still cut the same segments, and every job is asked for the same ones.
func TestDownloadStablePlan(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{})
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	before, err := dx.svc.MediaPlaylist(ctx, sess, VideoRendition)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := dx.f.Store.GetMediaFile(ctx, access.System, dx.hlsFileID)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime, err := dx.svc.statMedia(loc)
	if err != nil {
		t.Fatal(err)
	}
	if err := dx.f.Store.SetKeyframes(ctx, dx.hlsFileID, 0, library.KeyframeIndex{Size: size, Mtime: mtime, TimesMS: []int64{0, 9000, 20000}, DurationMs: 600_000}); err != nil {
		t.Fatal(err)
	}
	signer, _ := NewSigner(testKey)
	again, err := New(Deps{DB: dx.f.DB, Access: dx.f.Access, Library: dx.f.Store, Worker: dx.w, Signer: signer, Roots: map[string]string{"films": dx.films},
		DataDir: dx.dataDir, Now: dx.clock.Now, Downloads: DownloadSettings{Enabled: true, Levels: DownloadLevels}})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close(ctx)
	id, tok := splitDL(t, d.URL)
	sess2, err := again.ResolveDownload(ctx, id, tok)
	if err != nil {
		t.Fatal(err)
	}
	after, err := again.MediaPlaylist(ctx, sess2, VideoRendition)
	if err != nil || string(after) != string(before) {
		t.Fatalf("playlist changed after a restart and a new index (%v)", err)
	}
	dx.w.Forget() // the worker restarted: the job is created again
	body, _, err := again.Segment(ctx, sess2, VideoRendition, 3)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	reqs := dx.w.Counts().CreatedReqs
	if !slices.Equal(reqs[len(reqs)-1].SegmentStartsMS, sess.Plan.Segments.StartsMS) {
		t.Error("a re-created job got other cut points")
	}
}

func TestDownloadIndependentOfPlaySessions(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	ps := dx.create(dx.alice, CreateRequest{MediaFileID: dx.hlsFileID})
	d := dx.createDL(dx.alice, DownloadRequest{})
	// Creating the grant did not end the play session.
	if _, err := dx.svc.Get(ctx, dx.alice, ps.ID); err != nil {
		t.Fatalf("play session after creating a grant: %v", err)
	}
	// A new play session on the device, and its stop, leave the grant.
	ps2 := dx.create(dx.alice, CreateRequest{})
	if err := dx.svc.Stop(ctx, dx.alice, ps2.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := dx.resolve(d.URL); err != nil {
		t.Fatalf("grant after play sessions came and went: %v", err)
	}
	page, err := dx.svc.List(ctx, dx.alice, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range page.Sessions {
		if v.ID == d.ID {
			t.Error("the grant is listed as a play session")
		}
	}
	for _, e := range dx.playEvents() {
		if e.PlaySessionID == d.ID {
			t.Errorf("playback event for the grant: %+v", e)
		}
	}
	// A play session's URL does not open a grant, nor the reverse.
	psID, psTok := tokenOf(t, ps.URL)
	if _, err := dx.svc.ResolveDownload(ctx, psID, psTok); !errors.Is(err, ErrNotFound) {
		t.Errorf("play token on a grant: %v", err)
	}
	id, tok := splitDL(t, d.URL)
	if _, err := dx.svc.ResolveSigned(ctx, id, tok); !errors.Is(err, ErrNotFound) {
		t.Errorf("download token as a play token: %v", err)
	}
}

func TestDownloadResolveFailures(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{})
	id, tok := splitDL(t, d.URL)
	other, _ := NewSigner(mustURLKey(vault.GenerateKeyFile()))
	tampered := []byte(tok)
	tampered[10] ^= 1
	for label, c := range map[string][2]string{
		"tampered":      {id, string(tampered)},
		"other key":     {id, other.SignDownload(id)},
		"unknown grant": {"00000000-0000-4000-8000-000000000000", dx.svc.signer.SignDownload("00000000-0000-4000-8000-000000000000")},
		"bad id":        {"nope", tok},
		"short":         {id, tok[:42]},
		"padded":        {id, tok + "="},
	} {
		if _, err := dx.svc.ResolveDownload(ctx, c[0], c[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", label, err)
		}
	}
	// Renewing keeps the URL and moves the expiry.
	dx.clock.Add(47 * time.Hour)
	r, err := dx.svc.RenewDownload(ctx, dx.alice, d.ID)
	if err != nil || r.URL != d.URL || r.ExpiresAt != dx.clock.Now().Add(48*time.Hour).UnixMilli() {
		t.Fatalf("renew: %+v %v", r, err)
	}
	dx.clock.Add(47 * time.Hour)
	if _, err := dx.resolve(d.URL); err != nil {
		t.Fatalf("renewed grant: %v", err)
	}
	// Past the expiry: 404, read as expired, cannot be renewed.
	dx.clock.Add(2 * time.Hour)
	if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired grant resolved: %v", err)
	}
	g, err := dx.svc.GetDownload(ctx, dx.alice, d.ID)
	if err != nil || g.State != DownloadExpired || g.URL != "" || g.EndedAt == nil {
		t.Errorf("expired grant reads %+v %v", g, err)
	}
	if _, err := dx.svc.RenewDownload(ctx, dx.alice, d.ID); !errors.Is(err, ErrDownloadEnded) {
		t.Errorf("renew expired: %v", err)
	}
	// The sweep writes it, without an event, and removes it 7 days on.
	n0 := len(dx.events())
	if n, err := dx.svc.SweepDownloads(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if len(dx.events()) != n0 {
		t.Error("expiry was announced")
	}
	dx.clock.Add(6 * 24 * time.Hour)
	if _, err := dx.svc.SweepDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.GetDownload(ctx, dx.alice, d.ID); err != nil {
		t.Errorf("ended grant gone before 7 days: %v", err)
	}
	dx.clock.Add(25 * time.Hour)
	if _, err := dx.svc.SweepDownloads(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.GetDownload(ctx, dx.alice, d.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("ended grant kept past 7 days: %v", err)
	}
}

func revokedAs(t *testing.T, dx *dlFixture, p auth.Principal, id, reason string) {
	t.Helper()
	g, err := dx.svc.GetDownload(context.Background(), p, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	if g.State != DownloadRevoked || g.RevokedReason != reason || g.URL != "" || g.EndedAt == nil {
		t.Fatalf("grant %s: state %s reason %s url %q", id, g.State, g.RevokedReason, g.URL)
	}
	for _, e := range dx.events() {
		if e.DownloadID == id && e.State == DownloadRevoked {
			return
		}
	}
	t.Errorf("no revoked event for %s", id)
}

func TestDownloadRevocations(t *testing.T) {
	ctx := context.Background()
	t.Run("signed_out", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if err := dx.signOut(dx.alice.SessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved after sign-out: %v", err)
		}
		// The row stays for the device, without its sign-in session.
		revokedAs(t, dx, dx.alice, d.ID, RevokedSignedOut)
		var sid *string
		if err := dx.f.DB.QueryRow(`SELECT auth_session_id FROM downloads WHERE id = ?`, d.ID).Scan(&sid); err != nil || sid != nil {
			t.Errorf("auth_session_id %v %v", sid, err)
		}
	})
	t.Run("download narrowed to view", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		view := access.View
		sh := dx.f.FilmsShare
		if _, err := dx.f.Access.UpdateShare(ctx, access.Actor{UserID: dx.f.AdminID}, sh.ID, sh.Revision, access.SharePatch{Action: &view}); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved: %v", err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedAccessRemoved)
		if _, err := dx.svc.CreateDownload(ctx, dx.alice, DownloadRequest{ItemID: dx.f.MatrixID, Choice: DownloadChoice{Level: LevelHighest}, Capabilities: appleTVCaps()}); !errors.Is(err, ErrDownloadsNotPermitted) {
			t.Errorf("create: %v", err)
		}
		if _, err := dx.svc.GetDownloadOptions(ctx, dx.alice, dx.f.MatrixID, "", appleTVCaps()); !errors.Is(err, ErrDownloadsNotPermitted) {
			t.Errorf("options: %v", err)
		}
		if _, err := dx.svc.RenewDownload(ctx, dx.alice, d.ID); !errors.Is(err, ErrDownloadsNotPermitted) {
			t.Errorf("renew: %v", err)
		}
	})
	t.Run("share revoked across devices", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		d2 := dx.createDL(dx.alice2, DownloadRequest{})
		dx.f.Access.OnChange(dx.svc.OnAccessChange)
		if err := dx.f.Access.Revoke(ctx, access.Actor{UserID: dx.f.AdminID}, dx.f.FilmsShare.ID); err != nil {
			t.Fatal(err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedAccessRemoved)
		revokedAs(t, dx, dx.alice2, d2.ID, RevokedAccessRemoved)
	})
	t.Run("access_removed", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if err := dx.f.Access.Revoke(ctx, access.Actor{UserID: dx.f.AdminID}, dx.f.FilmsShare.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved: %v", err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedAccessRemoved)
	})
	t.Run("access_removed by the sweep", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if err := dx.f.Access.Revoke(ctx, access.Actor{UserID: dx.f.AdminID}, dx.f.FilmsShare.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := dx.svc.SweepDownloads(ctx); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedAccessRemoved)
	})
	t.Run("file_changed", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		dx.writeFile("The Matrix (1999)/The Matrix (1999) - 4K.mkv", "replaced with something longer")
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved: %v", err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedFileChanged)
	})
	t.Run("file_changed by the sweep", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		p := filepath.Join(dx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(p, later, later); err != nil {
			t.Fatal(err)
		}
		if n, err := dx.svc.SweepDownloads(ctx); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedFileChanged)
	})
	t.Run("file unreadable is not changed", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		p := filepath.Join(dx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
		if err := os.Rename(p, p+".away"); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrMediaUnavailable) || errors.Is(err, ErrNotFound) {
			t.Errorf("resolved without its file: %v, want media unavailable", err)
		}
		if _, err := dx.svc.SweepDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p+".away", p); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); err != nil {
			t.Errorf("grant did not survive a file briefly gone: %v", err)
		}
	})
	t.Run("file marked missing keeps the grant", func(t *testing.T) {
		// A scan that does not find the file marks it missing; only the
		// next scan that still does not find it removes it. Meanwhile the
		// grant stays live, its URLs say "come back" rather than "ended",
		// and the grant says why.
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		p := filepath.Join(dx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
		if err := os.Rename(p, p+".away"); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.f.DB.Exec(`UPDATE media_files SET missing_since = 1 WHERE id = ?`, dx.hlsFileID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrMediaUnavailable) {
			t.Errorf("resolved a missing file: %v, want media unavailable", err)
		}
		if _, err := dx.svc.SweepDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		g, err := dx.svc.GetDownload(ctx, dx.alice, d.ID)
		if err != nil || g.State != DownloadReady || !g.SourceMissing || g.URL == "" {
			t.Fatalf("grant of a missing file: %+v %v", g, err)
		}
		pg, err := dx.svc.ListDownloads(ctx, dx.alice, "", 0)
		if err != nil || len(pg.Downloads) != 1 || !pg.Downloads[0].SourceMissing {
			t.Errorf("list: %+v %v", pg, err)
		}
		// A grant created before the file went is prepared only once it
		// is back: preparation does not revoke a missing file's grant.
		// The file returns and the next scan clears the mark.
		if err := os.Rename(p+".away", p); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.f.DB.Exec(`UPDATE media_files SET missing_since = NULL WHERE id = ?`, dx.hlsFileID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); err != nil {
			t.Errorf("after the file came back: %v", err)
		}
		if g, _ := dx.svc.GetDownload(ctx, dx.alice, d.ID); g.SourceMissing {
			t.Error("source_missing after the file came back")
		}
	})
	t.Run("preparing grant of a missing file", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if _, err := dx.f.DB.Exec(`UPDATE downloads SET state = 'preparing' WHERE id = ?`, d.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.f.DB.Exec(`UPDATE media_files SET missing_since = 1 WHERE id = ?`, dx.hlsFileID); err != nil {
			t.Fatal(err)
		}
		if err := dx.svc.prepare(ctx, d.ID); !errors.Is(err, ErrMediaUnavailable) {
			t.Errorf("prepare of a missing file: %v", err)
		}
		if g, _ := dx.svc.GetDownload(ctx, dx.alice, d.ID); g.State != DownloadPreparing || !g.SourceMissing {
			t.Errorf("grant %s missing %v", g.State, g.SourceMissing)
		}
	})
	t.Run("file_removed", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if _, err := dx.f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, dx.hlsFileID); err != nil {
			t.Fatal(err)
		}
		if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved: %v", err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedFileRemoved)
	})
	t.Run("file_removed by the sweep", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		if _, err := dx.f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, dx.hlsFileID); err != nil {
			t.Fatal(err)
		}
		if n, err := dx.svc.SweepDownloads(ctx); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		revokedAs(t, dx, dx.alice, d.ID, RevokedFileRemoved)
	})
	t.Run("downloads off for the server", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		d := dx.createDL(dx.alice, DownloadRequest{})
		signer, _ := NewSigner(testKey)
		off, err := New(Deps{DB: dx.f.DB, Access: dx.f.Access, Library: dx.f.Store, Worker: dx.w, Signer: signer, Roots: map[string]string{"films": dx.films}, Now: dx.clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		defer off.Close(ctx)
		if s := off.DownloadSettings(); s.Enabled || len(s.Levels) != 0 {
			t.Errorf("settings %+v", s)
		}
		id, tok := splitDL(t, d.URL)
		if _, err := off.ResolveDownload(ctx, id, tok); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolved with downloads off: %v", err)
		}
		if n, err := off.SweepDownloads(ctx); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		g, err := off.GetDownload(ctx, dx.alice, d.ID)
		if err != nil || g.RevokedReason != RevokedDownloadsDisabled {
			t.Errorf("grant %+v %v", g, err)
		}
		for _, err := range []error{
			func() error {
				_, err := off.GetDownloadOptions(ctx, dx.alice, dx.f.MatrixID, "", appleTVCaps())
				return err
			}(),
			func() error {
				_, err := off.CreateDownload(ctx, dx.alice, DownloadRequest{ItemID: dx.f.MatrixID, Choice: DownloadChoice{Level: LevelHighest}, Capabilities: appleTVCaps()})
				return err
			}(),
			func() error { _, err := off.RenewDownload(ctx, dx.alice, d.ID); return err }(),
		} {
			if !errors.Is(err, ErrDownloadsDisabled) {
				t.Errorf("with downloads off: %v", err)
			}
		}
		// Listing and deleting keep working.
		if pg, err := off.ListDownloads(ctx, dx.alice, "", 0); err != nil || len(pg.Downloads) != 1 {
			t.Errorf("list: %+v %v", pg, err)
		}
		if err := off.DeleteDownload(ctx, dx.alice, d.ID); err != nil {
			t.Errorf("delete: %v", err)
		}
	})
}

func TestDownloadDeviceScopeAndLimit(t *testing.T) {
	dx := newDLFixture(t, func(d *Deps) { d.Downloads.MaxPerDevice = 2 })
	ctx := context.Background()
	d1 := dx.createDL(dx.alice, DownloadRequest{})
	dx.createDL(dx.alice, DownloadRequest{Subtitles: []string{}})
	// The same user's other device sees nothing of them.
	if _, err := dx.svc.GetDownload(ctx, dx.alice2, d1.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("other device get: %v", err)
	}
	if _, err := dx.svc.RenewDownload(ctx, dx.alice2, d1.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("other device renew: %v", err)
	}
	if err := dx.svc.DeleteDownload(ctx, dx.alice2, d1.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("other device delete: %v", err)
	}
	if pg, err := dx.svc.ListDownloads(ctx, dx.alice2, "", 0); err != nil || len(pg.Downloads) != 0 {
		t.Errorf("other device list: %+v %v", pg, err)
	}
	// The third live grant of the device is refused; another device is
	// not counted.
	_, err := dx.svc.CreateDownload(ctx, dx.alice, DownloadRequest{ItemID: dx.f.MatrixID, Choice: DownloadChoice{Level: LevelHighest}, Capabilities: appleTVCaps()})
	if !errors.Is(err, ErrDownloadLimit) {
		t.Fatalf("third grant: %v", err)
	}
	dx.createDL(dx.alice2, DownloadRequest{})
	// Deleting one frees its place; its jobs go.
	if err := dx.svc.DeleteDownload(ctx, dx.alice, d1.ID); err != nil {
		t.Fatal(err)
	}
	dx.drain()
	dx.createDL(dx.alice, DownloadRequest{})
	// Paging, newest first.
	pg, err := dx.svc.ListDownloads(ctx, dx.alice, "", 1)
	if err != nil || len(pg.Downloads) != 1 || pg.NextCursor == "" {
		t.Fatalf("page 1: %+v %v", pg, err)
	}
	pg2, err := dx.svc.ListDownloads(ctx, dx.alice, pg.NextCursor, 1)
	if err != nil || len(pg2.Downloads) != 1 || pg2.NextCursor != "" || pg2.Downloads[0].CreatedAt > pg.Downloads[0].CreatedAt {
		t.Fatalf("page 2: %+v %v", pg2, err)
	}
	if _, err := dx.svc.ListDownloads(ctx, dx.alice, "nope", 1); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("bad cursor: %v", err)
	}
	live, preparing, err := dx.svc.DownloadCounts(ctx)
	if err != nil || live != 3 || preparing != 0 {
		t.Errorf("counts %d %d %v", live, preparing, err)
	}
}

func TestDownloadPreparing(t *testing.T) {
	gate := make(chan struct{})
	dx := newDLFixture(t, func(d *Deps) { d.PrepareWait = 50 * time.Millisecond })
	dx.w.KeyframesGate = gate
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{})
	if d.State != DownloadPreparing || d.TotalSegments != nil || d.URL == "" {
		t.Fatalf("grant %+v", d)
	}
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.MasterPlaylist(ctx, sess); !errors.Is(err, ErrPreparing) {
		t.Errorf("master while preparing: %v", err)
	}
	if _, err := dx.svc.SubtitleVTT(ctx, sess, "e3"); !errors.Is(err, ErrPreparing) {
		t.Errorf("subtitle while preparing: %v", err)
	}
	if live, preparing, _ := dx.svc.DownloadCounts(ctx); live != 1 || preparing != 1 {
		t.Errorf("counts %d %d", live, preparing)
	}
	// The preparation goes on in the background, past any request.
	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for {
		g, err := dx.svc.GetDownload(ctx, dx.alice, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if g.State == DownloadReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %s", g.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ev := dx.events(); len(ev) != 1 || ev[0].State != DownloadReady {
		t.Errorf("events %+v", ev)
	}
}

func TestDownloadPrepareWorkerTrouble(t *testing.T) {
	ctx := context.Background()
	t.Run("unavailable then back", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		dx.w.SetErr(errors.New("dial tcp: connection refused"))
		d := dx.createDL(dx.alice, DownloadRequest{})
		if d.State != DownloadPreparing {
			t.Fatalf("state %s", d.State)
		}
		if dx.svc.DownloadWorkerDownFor() < 0 || dx.svc.dlWorkerDownSince.Load() == 0 {
			t.Error("the outage was not noted")
		}
		dx.drain()
		dx.w.SetErr(nil)
		// A retry waits out the back-off; the sweep starts it.
		dx.clock.Add(prepareRetryAfter + time.Second)
		if _, err := dx.svc.SweepDownloads(ctx); err != nil {
			t.Fatal(err)
		}
		dx.drain()
		g, _ := dx.svc.GetDownload(ctx, dx.alice, d.ID)
		if g.State != DownloadReady || dx.svc.DownloadWorkerDownFor() != 0 {
			t.Errorf("after the worker came back: %s, down for %v", g.State, dx.svc.DownloadWorkerDownFor())
		}
	})
	t.Run("file refused", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		dx.w.SetErr(&worker.Error{Status: 422, Code: worker.CodeUnsupported, Message: "no"})
		d := dx.createDL(dx.alice, DownloadRequest{})
		dx.drain()
		g, _ := dx.svc.GetDownload(ctx, dx.alice, d.ID)
		if g.State != DownloadFailed || g.FailureCode != FailureSourceUnsupported || g.URL != "" {
			t.Fatalf("grant %+v", g)
		}
		if ev := dx.events(); len(ev) != 1 || ev[0].State != DownloadFailed {
			t.Errorf("events %+v", ev)
		}
		if _, err := dx.svc.RenewDownload(ctx, dx.alice, d.ID); !errors.Is(err, ErrDownloadEnded) {
			t.Errorf("renew failed grant: %v", err)
		}
	})
	t.Run("copy refused is converted before ready", func(t *testing.T) {
		dx := newDLFixture(t, nil)
		dx.w.RefuseCopyAudio = true
		d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelHighest, AudioStreams: []int{1}}})
		if d.State != DownloadReady || d.AudioTracks[0].Delivery != DeliveryEAC3 {
			t.Fatalf("grant %s audio %+v", d.State, d.AudioTracks)
		}
		sess, err := dx.resolve(d.URL)
		if err != nil {
			t.Fatal(err)
		}
		m, err := dx.svc.MasterPlaylist(ctx, sess)
		if err != nil || !strings.Contains(string(m), "ec-3") {
			t.Errorf("master %v:\n%s", err, m)
		}
	})
}

func TestDownloadAuthHookKeepsPlaySessionsSeparate(t *testing.T) {
	dx := newDLFixture(t, nil)
	ps := dx.create(dx.alice, CreateRequest{})
	d := dx.createDL(dx.alice, DownloadRequest{})
	other := dx.createDL(dx.alice2, DownloadRequest{})
	if err := dx.signOut(dx.alice.SessionID); err != nil {
		t.Fatal(err)
	}
	dx.drain()
	revokedAs(t, dx, dx.alice, d.ID, RevokedSignedOut)
	if _, err := dx.resolve(other.URL); err != nil {
		t.Errorf("the other device's grant: %v", err)
	}
	stopped := false
	for _, e := range dx.playEvents() {
		if e.PlaySessionID == ps.ID && e.Type == EventStopped {
			stopped = true
		}
	}
	if !stopped {
		t.Error("the play session was not ended by the sign-out")
	}
}

func TestDownloadMasterMarksServed(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelHighest, AudioMode: AudioSurround}})
	sess, _ := dx.resolve(d.URL)
	if _, err := dx.svc.MasterPlaylist(ctx, sess); err != nil {
		t.Fatal(err)
	}
	var served int
	if err := dx.f.DB.QueryRow(`SELECT master_served FROM downloads WHERE id = ?`, d.ID).Scan(&served); err != nil || served != 1 {
		t.Errorf("master_served %d %v", served, err)
	}
	// AAC 5.1 renditions say so.
	m, _ := dx.svc.MasterPlaylist(ctx, sess)
	if strings.Count(string(m), `CHANNELS="6"`) != 2 {
		t.Errorf("master:\n%s", m)
	}
	body, _, err := dx.svc.Segment(ctx, sess, AudioRendition(1), 0)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	reqs := dx.w.Counts().CreatedReqs
	if a := reqs[len(reqs)-1].Audio; a == nil || a.Mode != worker.HLSAudioAAC || a.Channels != 6 {
		t.Errorf("audio job %+v", a)
	}
	var plan Plan
	var raw string
	if err := dx.f.DB.QueryRow(`SELECT plan FROM downloads WHERE id = ?`, d.ID).Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &plan) != nil || plan.Segments == nil {
		t.Errorf("stored plan %v %.80s", err, raw)
	}
}

// TestDownloadPrepareHoldsNoJobs: preparing a grant checks with the worker
// that its copied audio can be copied, but leaves no job behind. Jobs of
// grants nobody is fetching filled the worker's download job cap (shared
// by every grant), so a grant that was being fetched was refused busy.
func TestDownloadPrepareHoldsNoJobs(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	var ds []Download
	for range 4 {
		d := dx.createDL(dx.alice, DownloadRequest{})
		if d.State != DownloadReady {
			t.Fatalf("state %s", d.State)
		}
		ds = append(ds, d)
	}
	c := dx.w.Counts()
	if len(c.Created) == 0 {
		t.Fatal("preparation created no job: the copy check did not run")
	}
	if live := dx.w.LiveJobs(); len(live) != 0 {
		t.Fatalf("jobs left after preparing four grants: %v", live)
	}
	// The first grant is fetched: its jobs are created on demand.
	sess, err := dx.resolve(ds[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.Init(ctx, sess, "a1"); err != nil {
		t.Fatalf("init of a ready grant: %v", err)
	}
	if live := dx.w.LiveJobs(); len(live) != 1 || live[0] != sess.Plan.Jobs["a1"] {
		t.Errorf("jobs after one fetch: %v", live)
	}
}

// TestDownloadBusyIsNotAnOutage: a worker that answers busy is up, so it
// stops the outage clock rather than starting it (the download route would
// otherwise answer 503 at once after two minutes of a full job cap).
func TestDownloadBusyIsNotAnOutage(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	d := dx.createDL(dx.alice, DownloadRequest{})
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	dx.w.SetErr(errors.New("dial tcp: connection refused"))
	if _, err := dx.svc.Init(ctx, sess, "a1"); !errors.Is(err, ErrWorkerUnavailable) || errors.Is(err, ErrWorkerBusy) {
		t.Fatalf("worker down: %v", err)
	}
	dx.clock.Add(time.Minute)
	if dx.svc.DownloadWorkerDownFor() < time.Minute {
		t.Fatalf("outage not noted: %v", dx.svc.DownloadWorkerDownFor())
	}
	dx.w.SetErr(&worker.Error{Status: 503, Code: worker.CodeBusy, Message: "worker at its HLS job limit"})
	_, err = dx.svc.Init(ctx, sess, "a1")
	if !errors.Is(err, ErrWorkerBusy) || !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("busy worker: %v", err)
	}
	dx.clock.Add(5 * time.Minute)
	if got := dx.svc.DownloadWorkerDownFor(); got != 0 {
		t.Errorf("a busy answer left the outage clock at %v", got)
	}
	dx.w.SetErr(nil)
}
