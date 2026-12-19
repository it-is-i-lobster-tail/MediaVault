package playback

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbacktest"
)

// testClock is a settable clock.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fixture is a playback service over the library fixture with media files
// on disk and signed-in devices.
type fixture struct {
	t       *testing.T
	f       *librarytest.Fixture
	svc     *Service
	w       *playbacktest.FakeWorker
	clock   *testClock
	films   string // the "films" media root
	tv      string // the "tv" media root
	dataDir string

	alice, alice2, bob, admin auth.Principal

	mu        sync.Mutex
	playEvts  []PlaybackEvent
	udEvts    []UserDataEvent
	directID  string // Matrix "" version: mp4, h264 + aac, plays direct
	hlsFileID string // Matrix "4K" version: mkv, hevc + ac3 5.1 + aac, subtitles
}

var testKey = mustURLKey(vault.GenerateKeyFile())

// mustURLKey is the URL-signing key of a key file, as the server derives it.
func mustURLKey(file []byte) vault.Key {
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		panic(err)
	}
	k, err := kr.URLSigningKey()
	if err != nil {
		panic(err)
	}
	return k
}

func directProbe() worker.ProbeResult {
	return worker.ProbeResult{
		Container: "mp4", DurationMS: 600_000, BitRate: 5_200_000,
		Video: []worker.VideoStream{{Index: 0, Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
			FrameRate: 24, BitDepth: 8, HDR: "sdr", CodecTag: "avc1", BitRate: 5_000_000, Default: true}},
		Audio: []worker.AudioStream{{Index: 1, Codec: "aac", Profile: "LC", Channels: 2, BitRate: 160_000, Language: "en", Default: true}},
		Subtitles: []worker.SubtitleStream{
			{Index: 2, Codec: "mov_text", Text: true, Language: "en"},
		},
	}
}

func hlsProbe() worker.ProbeResult {
	return worker.ProbeResult{
		Container: "mkv", DurationMS: 600_000, BitRate: 20_000_000,
		Video: []worker.VideoStream{{Index: 0, Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
			FrameRate: 24, BitDepth: 10, HDR: "hdr10", CodecTag: "hev1", BitRate: 18_000_000, Default: true}},
		Audio: []worker.AudioStream{
			{Index: 1, Codec: "ac3", Channels: 6, BitRate: 640_000, Language: "en", Default: true},
			{Index: 2, Codec: "dts", Channels: 6, BitRate: 1_500_000, Language: "de"},
		},
		Subtitles: []worker.SubtitleStream{
			{Index: 3, Codec: "subrip", Text: true, Language: "en"},
			{Index: 4, Codec: "hdmv_pgs_subtitle", Text: false, Language: "en"},
		},
	}
}

func appleTVCaps() Capabilities {
	return Capabilities{
		VideoCodecs: []string{"h264", "hevc"}, HDR: []string{"sdr", "hdr10"}, MaxWidth: 3840, MaxHeight: 2160,
		AudioCodecs: []string{"aac", "ac3", "eac3"}, MaxAudioChannels: 6,
	}
}

func newFixture(t *testing.T) *fixture { t.Helper(); return newFixtureWith(t, nil) }

// newFixtureWith is newFixture with the service's Deps adjusted by edit.
func newFixtureWith(t *testing.T, edit func(*Deps)) *fixture {
	t.Helper()
	ctx := context.Background()
	lf := librarytest.Seed(t)
	fx := &fixture{
		t: t, f: lf, w: playbacktest.New(), clock: &testClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
		films: t.TempDir(), tv: t.TempDir(), dataDir: t.TempDir(),
	}
	fx.directID, fx.hlsFileID = lf.MatrixFileIDs[0], lf.MatrixFileIDs[1]
	for id, p := range map[string]worker.ProbeResult{fx.directID: directProbe(), fx.hlsFileID: hlsProbe()} {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		d := p.DurationMS
		if err := lf.Store.Write(ctx, func(w *library.Writer) error {
			return w.SetProbeResult(ctx, id, library.ProbeData{Container: p.Container, DurationMs: &d, Probe: b})
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		"The Matrix (1999)/The Matrix (1999).mkv", "The Matrix (1999)/The Matrix (1999) - 4K.mkv",
		"The Matrix (1999)/The Matrix (1999).en.srt",
	} {
		fx.writeFile(rel, "content of "+rel)
	}
	fx.alice = fx.signIn(lf.AliceID, "dev-alice-1", false)
	fx.alice2 = fx.signIn(lf.AliceID, "dev-alice-2", false)
	fx.bob = fx.signIn(lf.BobID, "dev-bob", false)
	fx.admin = fx.signIn(lf.AdminID, "dev-admin", true)

	signer, err := NewSigner(testKey)
	if err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		Access: lf.Access, DB: lf.DB, Library: lf.Store, Worker: fx.w, Signer: signer,
		Roots:   map[string]string{"films": fx.films, "tv": fx.tv},
		DataDir: fx.dataDir, Now: fx.clock.Now,
	}
	if edit != nil {
		edit(&deps)
	}
	fx.svc, err = New(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fx.svc.Close(context.Background()) })
	fx.svc.OnPlayback(func(e PlaybackEvent) { fx.mu.Lock(); fx.playEvts = append(fx.playEvts, e); fx.mu.Unlock() })
	fx.svc.OnUserDataChanged(func(e UserDataEvent) { fx.mu.Lock(); fx.udEvts = append(fx.udEvts, e); fx.mu.Unlock() })
	return fx
}

// drain waits for the service's background work (job deletions, keyframe
// indexes, subtitle conversions) to finish.
func (fx *fixture) drain() { fx.svc.bgWG.Wait() }

// row reads a play session row, ended or not.
func (fx *fixture) row(id string) Session {
	fx.t.Helper()
	var userID string
	if err := fx.f.DB.QueryRow(`SELECT user_id FROM play_sessions WHERE id = ?`, id).Scan(&userID); err != nil {
		fx.t.Fatalf("play session %s: %v", id, err)
	}
	r, err := fx.svc.q.GetUserPlaySession(context.Background(), playbackdb.GetUserPlaySessionParams{ID: id, UserID: userID})
	if err != nil {
		fx.t.Fatal(err)
	}
	sess, err := sessionFromRow(r)
	if err != nil {
		fx.t.Fatal(err)
	}
	return sess
}

// signOut deletes an auth session the way auth does: playback's hook runs
// inside the deleting transaction, its after work once it has committed.
func (fx *fixture) signOut(authSessionID string) error {
	ctx := context.Background()
	var after func()
	err := db.Tx(ctx, fx.f.DB, func(tx *sql.Tx) error {
		var err error
		if after, err = fx.svc.EndAuthSessions(ctx, tx, []string{authSessionID}); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, authSessionID)
		return err
	})
	if err == nil && after != nil {
		after()
	}
	return err
}

func (fx *fixture) writeFile(rel, content string) {
	fx.t.Helper()
	p := filepath.Join(fx.films, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		fx.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		fx.t.Fatal(err)
	}
}

// signIn inserts a device and an auth session for a user, as auth would.
func (fx *fixture) signIn(userID, deviceID string, all bool) auth.Principal {
	fx.t.Helper()
	now := time.Now().UnixMilli()
	sessID := db.NewID()
	if _, err := fx.f.DB.Exec(`INSERT INTO devices (id, user_id, name, platform, created_at, last_seen_at) VALUES (?, ?, 'd', 'cli', ?, ?)`,
		deviceID, userID, now, now); err != nil {
		fx.t.Fatal(err)
	}
	ah := sha256.Sum256([]byte("a" + sessID))
	rh := sha256.Sum256([]byte("r" + sessID))
	if _, err := fx.f.DB.Exec(`INSERT INTO sessions (id, device_id, user_id, access_hash, access_expires_at, refresh_hash, refresh_expires_at, created_at, rotated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, sessID, deviceID, userID, ah[:], int64(1)<<50, rh[:], int64(1)<<50, now, now); err != nil {
		fx.t.Fatal(err)
	}
	return auth.Principal{UserID: userID, DeviceID: deviceID, SessionID: sessID, AllLibraries: all}
}

func (fx *fixture) create(p auth.Principal, req CreateRequest) View {
	fx.t.Helper()
	if req.ItemID == "" {
		req.ItemID = fx.f.MatrixID
	}
	if req.Capabilities.VideoCodecs == nil {
		req.Capabilities = appleTVCaps()
	}
	v, err := fx.svc.Create(context.Background(), p, req)
	if err != nil {
		fx.t.Fatalf("create: %v", err)
	}
	return v
}

func (fx *fixture) playEvents() []PlaybackEvent {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]PlaybackEvent(nil), fx.playEvts...)
}

func (fx *fixture) userData(userID, itemID string) (played, playCount, position int64, ok bool) {
	fx.t.Helper()
	err := fx.f.DB.QueryRow(`SELECT played, play_count, position_ms FROM user_data WHERE user_id = ? AND item_id = ?`, userID, itemID).
		Scan(&played, &playCount, &position)
	return played, playCount, position, err == nil
}

// tokenOf splits a signed URL into its play session id and token.
func tokenOf(t *testing.T, url string) (string, string) {
	t.Helper()
	rest := url[len(PathPrefix):]
	var parts []string
	start := 0
	for i := 0; i < len(rest) && len(parts) < 2; i++ {
		if rest[i] == '/' {
			parts = append(parts, rest[start:i])
			start = i + 1
		}
	}
	if len(parts) != 2 {
		t.Fatalf("not a signed url: %q", url)
	}
	return parts[0], parts[1]
}
