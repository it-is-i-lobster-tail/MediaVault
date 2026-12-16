package playback

import (
	"context"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// x2Parts adds a movie of len(durs) parts (a duration of 0 is an unknown
// one) with files on disk, and returns its item id and file ids.
func x2Parts(t *testing.T, fx *fixture, name string, durs ...int64) (string, []string) {
	t.Helper()
	ctx := context.Background()
	var itemID string
	var files []string
	err := fx.f.Store.Write(ctx, func(w *library.Writer) error {
		id, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: fx.f.Films.ID, Kind: library.ItemMovie, ScanKey: name, Title: name})
		if err != nil {
			return err
		}
		itemID = id
		for i := range durs {
			rel := fmt.Sprintf("%s/%s - part%d.mp4", name, name, i+1)
			fid, err := w.UpsertMediaFile(ctx, library.MediaFileInput{
				LibraryID: fx.f.Films.ID, FolderID: fx.f.Films.Folders[0].ID, RelPath: rel, FileKey: "key:" + rel, Size: 1000, Mtime: 1,
			})
			if err != nil {
				return err
			}
			if err := w.AttachMediaFile(ctx, fid, id, "", i+1); err != nil {
				return err
			}
			files = append(files, fid)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range durs {
		p := directProbe()
		p.DurationMS = d
		fx.x2SetProbe(files[i], p)
		fx.writeFile(fmt.Sprintf("%s/%s - part%d.mp4", name, name, i+1), "part")
	}
	return itemID, files
}

func (fx *fixture) x2Create(itemID, fileID string, start *int64) View {
	fx.t.Helper()
	v, err := fx.svc.Create(context.Background(), fx.alice, CreateRequest{ItemID: itemID, MediaFileID: fileID, Capabilities: appleTVCaps(), StartPositionMs: start})
	if err != nil {
		fx.t.Fatalf("create: %v", err)
	}
	return v
}

// TestX2MultiPartResumeAtEveryBoundary: with the item's position at the
// start of part 2, the last millisecond of part 1 and so on, a create
// without media_file_id picks the part holding it and resumes inside it.
func TestX2MultiPartResumeAtEveryBoundary(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	item, files := x2Parts(t, fx, "Parts (2000)", 100_000, 200_000, 300_000)
	total := int64(600_000)
	cases := []struct {
		pos         int64
		part        int
		resume      int64
		offset      int64
		wantNextSet bool
	}{
		{40_000, 0, 40_000, 0, true},
		{99_999, 0, 99_999, 0, true},
		{100_000, 1, 0, 100_000, true},
		{100_001, 1, 1, 100_000, true},
		{299_999, 1, 199_999, 100_000, true},
		{300_000, 2, 0, 300_000, false},
		{539_999, 2, 239_999, 300_000, false},
	}
	for _, c := range cases {
		if _, err := fx.f.Store.SetProgress(ctx, fx.f.Alice(), item, c.pos, total, false); err != nil {
			t.Fatal(err)
		}
		v := fx.x2Create(item, "", nil)
		pl := v.Plan.Part
		if pl.Index != c.part || v.ResumePositionMs != c.resume || pl.OffsetMs != c.offset || pl.Count != 3 || pl.ItemDurationMs != total {
			t.Errorf("item position %d: part %d resume %d offset %d count %d item dur %d; want part %d resume %d offset %d",
				c.pos, pl.Index, v.ResumePositionMs, pl.OffsetMs, pl.Count, pl.ItemDurationMs, c.part, c.resume, c.offset)
		}
		if v.MediaFileID != files[c.part] {
			t.Errorf("item position %d: media file %s, want part %d", c.pos, v.MediaFileID, c.part)
		}
		if (pl.NextMediaFileID != "") != c.wantNextSet || (c.wantNextSet && pl.NextMediaFileID != files[c.part+1]) {
			t.Errorf("item position %d: next_media_file_id %q", c.pos, pl.NextMediaFileID)
		}
	}
	// An explicit part whose range does not hold the item's resume
	// position starts at 0.
	fx.f.Store.SetProgress(ctx, fx.f.Alice(), item, 450_000, total, false)
	if v := fx.x2Create(item, files[0], nil); v.ResumePositionMs != 0 || v.Plan.Part.Index != 0 {
		t.Errorf("explicit part 1 with the position in part 3: resume %d", v.ResumePositionMs)
	}
	if v := fx.x2Create(item, files[2], nil); v.ResumePositionMs != 150_000 {
		t.Errorf("explicit part 3: resume %d, want 150000", v.ResumePositionMs)
	}
}

// TestX2MultiPartProgressMapping: a report at file position p of part k
// stores item position offset(k)+p; the 90% end zone applies to the item,
// not to the part.
func TestX2MultiPartProgressMapping(t *testing.T) {
	ctx := context.Background()
	report := func(fx *fixture, v View, pos int64) library.UserData {
		t.Helper()
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: pos, State: StatePlaying}); err != nil {
			t.Fatal(err)
		}
		it, err := fx.f.Store.GetItem(ctx, fx.f.Alice(), v.ItemID)
		if err != nil {
			t.Fatal(err)
		}
		return it.UserData
	}
	t.Run("90% falls in part 2", func(t *testing.T) {
		fx := newFixture(t)
		item, files := x2Parts(t, fx, "Late (2001)", 100_000, 900_000)
		v := fx.x2Create(item, files[1], nil)
		if ud := report(fx, v, 799_999); ud.Played || ud.PositionMs != 899_999 {
			t.Errorf("at 89.9999%%: played %v position %d, want not played, 899999", ud.Played, ud.PositionMs)
		}
		fx.clock.Add(ProgressInterval * 2)
		if ud := report(fx, v, 800_000); !ud.Played || ud.PositionMs != 0 || ud.PlayCount != 1 {
			t.Errorf("at 90%%: %+v, want played, position cleared, count 1", ud)
		}
		fx.clock.Add(ProgressInterval * 2)
		report(fx, v, 850_000)
		fx.clock.Add(ProgressInterval * 2)
		if ud := report(fx, v, 900_000); ud.PlayCount != 1 {
			t.Errorf("play counted again in the same session: %d", ud.PlayCount)
		}
		// A report beyond the part clamps to its end, not into the next.
		fx.clock.Add(ProgressInterval * 2)
		report(fx, v, 5_000_000)
		var pos int64
		if err := fx.f.DB.QueryRow(`SELECT position_ms FROM play_sessions WHERE id = ?`, v.ID).Scan(&pos); err != nil || pos != 900_000 {
			t.Errorf("session position %d (%v), want clamped to the part's 900000", pos, err)
		}
	})
	t.Run("90% falls in part 1", func(t *testing.T) {
		fx := newFixture(t)
		item, files := x2Parts(t, fx, "Early (2002)", 950_000, 50_000)
		v := fx.x2Create(item, files[0], nil)
		if ud := report(fx, v, 899_999); ud.Played {
			t.Errorf("played at 89.9999%%: %+v", ud)
		}
		fx.clock.Add(ProgressInterval * 2)
		if ud := report(fx, v, 900_000); !ud.Played || ud.PlayCount != 1 {
			t.Errorf("at 90%% inside part 1: %+v, want played", ud)
		}
	})
	t.Run("part 2 start and stop at the end of part 1", func(t *testing.T) {
		fx := newFixture(t)
		item, files := x2Parts(t, fx, "Mid (2003)", 100_000, 100_000, 100_000)
		v := fx.x2Create(item, files[0], nil)
		pos := int64(100_000)
		if err := fx.svc.Stop(ctx, fx.alice, v.ID, &pos); err != nil {
			t.Fatal(err)
		}
		_, _, ipos, _ := fx.userData(fx.f.AliceID, item)
		if ipos != 100_000 {
			t.Fatalf("item position %d after stopping at the end of part 1", ipos)
		}
		v2 := fx.x2Create(item, "", nil)
		if v2.Plan.Part.Index != 1 || v2.ResumePositionMs != 0 {
			t.Fatalf("next play: part %d resume %d, want part 2 at 0", v2.Plan.Part.Index, v2.ResumePositionMs)
		}
		// Played in part 3: the item is played, then a fresh play starts at part 1.
		fx.clock.Add(ProgressInterval * 2)
		report(fx, v2, 20_000)
		v3 := fx.x2Create(item, files[2], nil)
		fx.clock.Add(ProgressInterval * 2)
		if ud := report(fx, v3, 80_000); !ud.Played {
			t.Fatalf("not played at 90%% of 3 parts: %+v", ud)
		}
		if v4 := fx.x2Create(item, "", nil); v4.Plan.Part.Index != 0 || v4.ResumePositionMs != 0 {
			t.Errorf("after the item was played: part %d resume %d", v4.Plan.Part.Index, v4.ResumePositionMs)
		}
		// Unplayed: also from the start.
		if _, err := fx.f.Store.SetPlayed(ctx, fx.f.Alice(), item, false); err != nil {
			t.Fatal(err)
		}
		if v5 := fx.x2Create(item, "", nil); v5.Plan.Part.Index != 0 || v5.ResumePositionMs != 0 {
			t.Errorf("after unplayed: part %d resume %d", v5.Plan.Part.Index, v5.ResumePositionMs)
		}
	})
	t.Run("continue watching shows the item once", func(t *testing.T) {
		fx := newFixture(t)
		item, files := x2Parts(t, fx, "Once (2004)", 100_000, 100_000, 100_000)
		v := fx.x2Create(item, files[1], nil)
		report(fx, v, 50_000)
		h, err := fx.f.Store.Home(ctx, fx.f.Alice())
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, it := range h.ContinueWatching {
			if it.ID == item {
				n++
			}
		}
		if n != 1 {
			t.Errorf("continue watching lists the multi-part item %d times", n)
		}
	})
	t.Run("a part with unknown duration", func(t *testing.T) {
		fx := newFixture(t)
		item, files := x2Parts(t, fx, "Unknown (2005)", 100_000, 0, 100_000)
		v := fx.x2Create(item, files[1], nil)
		if v.Plan.Part.Count != 3 || v.Plan.Part.Index != 1 {
			t.Fatalf("part %+v", v.Plan.Part)
		}
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 60_000, State: StatePlaying}); err != nil {
			t.Fatalf("progress in a part of unknown duration: %v", err)
		}
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 60_000_000_000, State: StatePlaying}); err == nil {
			t.Errorf("a position of 16 000 hours was accepted for an unknown duration")
		}
		for _, pos := range []int64{0, 99_999, 100_000, 5_000_000} {
			fx.f.Store.SetProgress(ctx, fx.f.Alice(), item, pos, 0, false)
			if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: item, Capabilities: appleTVCaps()}); err != nil {
				t.Errorf("create with item position %d and an unknown part: %v", pos, err)
			}
		}
	})
}

var _ = worker.CodeBusy
