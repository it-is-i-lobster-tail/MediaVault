package scan

import (
	"context"
	"testing"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// TestTriggerRecordedBrakesUnchanged: what started a scan is recorded, and
// changes nothing about how it runs: a watch or scheduled scan of a folder
// that emptied is braked like an admin's unforced scan.
func TestTriggerRecordedBrakesUnchanged(t *testing.T) {
	e := ttNew(t, func(o *ttOpts) { o.noWorker = true })
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.put("films/Alien (1979)/Alien (1979).mkv", "a")
	first := e.scan(lib.ID)
	if first.Trigger != scanfw.TriggerManual {
		t.Fatalf("Start recorded %q", first.Trigger)
	}
	e.rm("films/Alien (1979)")
	for _, trig := range []string{scanfw.TriggerWatch, scanfw.TriggerSchedule} {
		sc, err := e.svc.StartWith(context.Background(), lib.ID, scanfw.StartOptions{Trigger: trig})
		if err != nil {
			t.Fatal(err)
		}
		sc = e.waitScan(sc.ID)
		if sc.Trigger != trig || sc.State != scanfw.Done {
			t.Fatalf("scan = %+v", sc)
		}
		if !ttReportHas(e.entries(sc.ID), scanfw.CodeFolderUnavailable, "") || e.itemCount(lib.ID) != 1 {
			t.Fatalf("%s scan of an emptied folder: items %d, report %s", trig, e.itemCount(lib.ID), ttCodes(e.entries(sc.ID)))
		}
	}
	if _, err := e.svc.StartWith(context.Background(), lib.ID, scanfw.StartOptions{Trigger: "cron"}); err == nil {
		t.Fatal("unknown trigger accepted")
	}
}
