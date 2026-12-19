package podcast

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	podfeed "github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

type testApp struct {
	*Module
	*audiocore.App
}

func Open(c audiocore.Config) (testApp, error) {
	m := New()
	a, e := audiocore.Open(c, audiocoretest.DB(c), accesstest.Service(audiocoretest.DB(c)), audiocoretest.Quiet(), m)
	if e != nil {
		return testApp{}, e
	}
	return testApp{m, a}, nil
}
func podTestConfig(t *testing.T, online bool) audiocore.Config {
	t.Helper()
	f := audiocoretest.New(t, func() []audiocore.Module { return []audiocore.Module{New()} })
	f.App.Close()
	c := f.Config
	c.Podcasts = &PodcastConfig{Staging: filepath.Join(c.StateDir, "../pod-input"), Reports: filepath.Join(c.StateDir, "../pod-reports"), Store: filepath.Join(c.StateDir, "../pod-store"), Sources: []PodcastSource{{ID: "source", Library: "demo", Title: "Fixture", Online: online}}, MaxBytes: 512 << 20}
	paths := []string{c.Podcasts.Staging, c.Podcasts.Reports, c.Podcasts.Store}
	if online {
		c.Podcasts.Requests = filepath.Join(c.StateDir, "../pod-requests")
		paths = append(paths, c.Podcasts.Requests)
	}
	for _, p := range paths {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	if e := c.ValidatePodcasts(); e != nil {
		t.Fatal(e)
	}
	return c
}
func podTestBatch(t *testing.T, c audiocore.Config, name string, generation int64, data string) podfeed.Batch {
	t.Helper()
	dir := filepath.Join(c.Podcasts.Staging, name)
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "episode.mp3"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	return podfeed.Batch{Version: 1, ID: name, Source: "source", Generation: generation, Title: "Fixture", Episodes: []podfeed.Episode{{Key: "opaque", Title: "Episode", InFeed: true, Status: "available", Codec: "mp3", Bytes: int64(len(data)), File: name + "/episode.mp3", DurationMS: 1000, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}}}
}
func TestPodcastReportReplayTamperAndCandidate(t *testing.T) {
	c := podTestConfig(t, false)
	a, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	root, e := os.OpenRoot(c.Podcasts.Staging)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	ctx := t.Context()
	b := podTestBatch(t, c, "first", 1, "verified fixture")
	if e = a.importPodcastBatch(ctx, root, b); e != nil {
		t.Fatal(e)
	}
	if e = a.importPodcastBatch(ctx, root, b); e != nil {
		t.Fatal(e)
	}
	b.Episodes[0].Title = "tampered receipt"
	if e = a.importPodcastBatch(ctx, root, b); e == nil {
		t.Fatal("modified committed batch accepted")
	}
	b = podTestBatch(t, c, "bad", 2, "corrupt fixture")
	b.Episodes[0].Digest = strings.Repeat("a", 64)
	if e = a.importPodcastBatch(ctx, root, b); e == nil {
		t.Fatal("unverified audio accepted")
	}
	b = podTestBatch(t, c, "second", 2, "changed edition")
	if e = a.importPodcastBatch(ctx, root, b); e != nil {
		t.Fatal(e)
	}
	var current, digest string
	var editions, receipts int
	e = a.Read().QueryRow("SELECT e.current_edition,d.digest FROM podcast_episodes e JOIN podcast_editions d ON d.id=e.current_edition").Scan(&current, &digest)
	if e != nil || digest == b.Episodes[0].Digest {
		t.Fatalf("current edition silently replaced: %s %v", digest, e)
	}
	if e = a.Read().QueryRow("SELECT count(*) FROM podcast_editions").Scan(&editions); e != nil || editions != 2 {
		t.Fatalf("editions=%d %v", editions, e)
	}
	if e = a.Read().QueryRow("SELECT count(*) FROM podcast_receipts").Scan(&receipts); e != nil || receipts != 2 {
		t.Fatalf("receipts=%d %v", receipts, e)
	}
}
func TestPodcastOnlineReservations(t *testing.T) {
	c := podTestConfig(t, true)
	a, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	ctx := t.Context()
	root, e := os.OpenRoot(c.Podcasts.Staging)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	b := podTestBatch(t, c, "online", 1, "payload")
	if e = a.importPodcastBatch(ctx, root, b); e == nil {
		t.Fatal("missing reservation accepted")
	}
	if e = a.issuePodcastReservations(ctx); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(c.Podcasts.Requests, "source.json"))
	if e != nil {
		t.Fatal(e)
	}
	var reservation podReservation
	if e = json.Unmarshal(raw, &reservation); e != nil {
		t.Fatal(e)
	}
	b.Reservation = reservation.ID
	b.ReservationExpires = reservation.Expires
	if e = a.importPodcastBatch(ctx, root, b); e != nil {
		t.Fatal(e)
	}
	same := podTestBatch(t, c, "replay", 2, "payload")
	same.Reservation, same.ReservationExpires = b.Reservation, b.ReservationExpires
	if e = a.importPodcastBatch(ctx, root, same); e == nil {
		t.Fatal("reused reservation accepted")
	}
	if e = os.Remove(filepath.Join(c.Podcasts.Requests, "source.json")); e != nil {
		t.Fatal(e)
	}
	if e = a.importPodcastBatch(ctx, root, b); e != nil {
		t.Fatalf("committed replay performed reservation check: %v", e)
	}
	if _, e = os.Stat(filepath.Join(c.Podcasts.Requests, "acks", "online.json")); e != nil {
		t.Fatal(e)
	}
}

func TestPodcastRetentionProtectsMissingFeedAndPin(t *testing.T) {
	c := podTestConfig(t, true)
	a, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	ctx := context.Background()
	fixture := audiocoretest.On(c, a.Read())
	fixture.App = a.App
	fixture.Share(t, "admin", "demo")
	older := time.Now().Add(-40 * 24 * time.Hour).Unix()
	l := "demo"
	size := c.Podcasts.MaxBytes * 90 / 100
	e = a.Write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO podcast_shows(id,source,library,title,publisher,generation,refreshed) VALUES('show','source','demo','Title','',2,1)"); e != nil {
			return e
		}
		for i := 1; i <= 6; i++ {
			ep := fmt.Sprintf("e%d", i)
			digest := fmt.Sprintf("%064x", i)
			ed := fmt.Sprintf("ed%d", i)
			present := 2
			if i == 1 {
				present = 0
			}
			if _, e := tx.Exec(`INSERT INTO podcast_episodes(id,show_id,source_key,title,notes,published,seen_generation,status,current_edition) VALUES(?,'show',?,'Title','',?,?,'available',?)`, ep, ep, fmt.Sprint(i), present, ed); e != nil {
				return e
			}
			if _, e := tx.Exec("INSERT INTO podcast_editions VALUES(?,?,?,'mp3',1000)", ed, ep, digest); e != nil {
				return e
			}
			if _, e := tx.Exec("INSERT INTO podcast_blobs VALUES('demo',?,?,?,1)", digest, size/6, i); e != nil {
				return e
			}
			if _, e := tx.Exec("INSERT INTO podcast_states VALUES('admin',?,0,?,1,?)", ep, i == 2, older); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	if e = a.evictPodcast(ctx, l, 0); e != nil {
		t.Fatal(e)
	}
	for i, want := range []bool{true, true, false, true, true, true} {
		var present bool
		if e = a.Read().QueryRow("SELECT present FROM podcast_blobs WHERE digest=?", fmt.Sprintf("%064x", i+1)).Scan(&present); e != nil || present != want {
			t.Fatalf("blob %d present=%t want=%t err=%v", i+1, present, want, e)
		}
	}
}
