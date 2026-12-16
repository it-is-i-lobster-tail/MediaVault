package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// level is what one migration adds to the upgrade test: rows a database at
// that schema version would hold (written with that version's columns, so
// the SQL never has to change when later migrations alter a table), and a
// check, run after migrating to head, that those rows came through.
//
// A new migration adds one entry here. If it changes rows of an earlier
// level (a backfill, a column moved), the earlier level's check says what
// the upgraded rows must look like.
type level struct {
	fill  func(t *testing.T, d *sql.DB)
	check func(t *testing.T, d *sql.DB)
}

// Fixed ids so checks can find the rows.
const (
	fxUser    = "11111111-1111-4111-8111-111111111111"
	fxDevice  = "22222222-2222-4222-8222-222222222222"
	fxSession = "33333333-3333-4333-8333-333333333333"
	fxLibrary = "44444444-4444-4444-8444-444444444444"
	fxFolder  = "55555555-5555-4555-8555-555555555555"
	fxSeries  = "66666666-6666-4666-8666-666666666666"
	fxEpisode = "77777777-7777-4777-8777-777777777777"
	fxFile    = "88888888-8888-4888-8888-888888888888"
	fxScan    = "99999999-9999-4999-8999-999999999999"
	fxPlay    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	fxDivX    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

var levels = map[int]level{
	1: {
		fill: func(t *testing.T, d *sql.DB) {
			execAll(t, d,
				`INSERT INTO users (id, display_name, email, is_admin, all_libraries, created_at, updated_at) VALUES ('`+fxUser+`', 'Ada', 'ada@example.com', 1, 0, 1000, 1000)`,
				`INSERT INTO oidc_links (issuer, subject, user_id, created_at) VALUES ('https://id.example.com', 'sub-ada', '`+fxUser+`', 1000)`,
				`INSERT INTO devices (id, user_id, name, platform, created_at, last_seen_at) VALUES ('`+fxDevice+`', '`+fxUser+`', 'Ada''s iPhone', 'ios', 1000, 2000)`,
				`INSERT INTO sessions (id, device_id, user_id, access_hash, access_expires_at, refresh_hash, refresh_expires_at, created_at, rotated_at)
				 VALUES ('`+fxSession+`', '`+fxDevice+`', '`+fxUser+`', randomblob(32), 9000000000000, randomblob(32), 9000000000000, 1000, 1000)`,
				`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES ('`+fxLibrary+`', 'Shows', 'shows', 1000, 1000)`,
				`INSERT INTO library_folders (id, library_id, root, path) VALUES ('`+fxFolder+`', '`+fxLibrary+`', 'tv', '.')`,
				`INSERT INTO user_library_access (user_id, library_id) VALUES ('`+fxUser+`', '`+fxLibrary+`')`,
				`INSERT INTO items (id, library_id, kind, scan_key, title, sort_title, year, added_at, updated_at, child_count)
				 VALUES ('`+fxSeries+`', '`+fxLibrary+`', 'series', 'Show', 'Show', 'show', 2001, 1000, 1000, 1)`,
				`INSERT INTO items (id, library_id, kind, parent_id, series_id, scan_key, title, sort_title, season_number, index_number, added_at, updated_at)
				 VALUES ('`+fxEpisode+`', '`+fxLibrary+`', 'episode', '`+fxSeries+`', '`+fxSeries+`', 'Show/S01E01.mkv', 'Pilot', 'pilot', 1, 1, 1000, 1000)`,
				`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, container, duration_ms, probe, added_at)
				 VALUES ('`+fxFile+`', '`+fxLibrary+`', '`+fxFolder+`', '`+fxEpisode+`', 'Show/S01E01.mkv', '1:2', 12345, 1000, 'mkv', 1800000, '{}', 1000)`,
				`INSERT INTO user_data (user_id, item_id, played, play_count, position_ms, last_played_at, updated_at) VALUES ('`+fxUser+`', '`+fxEpisode+`', 0, 2, 600000, 3000, 3000)`,
				`INSERT INTO scans (id, library_id, state, created_at) VALUES ('`+fxScan+`', '`+fxLibrary+`', 'done', 1000)`,
				`INSERT INTO scan_entries (scan_id, severity, code, rel_path, message) VALUES ('`+fxScan+`', 'warning', 'unparsed_episode', 'tv:Show/x.mkv', 'no episode number')`,
				`INSERT INTO search_index (title, ref_id, ref_kind, library_id) VALUES ('Pilot', '`+fxEpisode+`', 'episode', '`+fxLibrary+`')`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var name, email string
			var admin int
			row(t, d, `SELECT display_name, email, is_admin FROM users WHERE id = '`+fxUser+`'`, &name, &email, &admin)
			if name != "Ada" || email != "ada@example.com" || admin != 1 {
				t.Errorf("user = %q %q admin=%d", name, email, admin)
			}
			var link string
			row(t, d, `SELECT user_id FROM oidc_links WHERE issuer = 'https://id.example.com' AND subject = 'sub-ada'`, &link)
			if link != fxUser {
				t.Errorf("oidc link -> %q", link)
			}
			var pos, plays int
			row(t, d, `SELECT position_ms, play_count FROM user_data WHERE user_id = '`+fxUser+`' AND item_id = '`+fxEpisode+`'`, &pos, &plays)
			if pos != 600000 || plays != 2 {
				t.Errorf("user_data position=%d plays=%d", pos, plays)
			}
			// Migration 6: users from before it may download, and the
			// last played time dates the progress for offline ordering.
			var may int
			row(t, d, `SELECT may_download FROM users WHERE id = '`+fxUser+`'`, &may)
			if may != 1 {
				t.Errorf("may_download = %d, want 1", may)
			}
			var progressAt sql.NullInt64
			row(t, d, `SELECT progress_at FROM user_data WHERE user_id = '`+fxUser+`' AND item_id = '`+fxEpisode+`'`, &progressAt)
			if !progressAt.Valid || progressAt.Int64 != 3000 {
				t.Errorf("progress_at = %v, want last_played_at 3000", progressAt)
			}
			var parent, file string
			row(t, d, `SELECT i.parent_id, m.id FROM items i JOIN media_files m ON m.item_id = i.id WHERE i.id = '`+fxEpisode+`'`, &parent, &file)
			if parent != fxSeries || file != fxFile {
				t.Errorf("episode parent=%q file=%q", parent, file)
			}
			var hits int
			row(t, d, `SELECT count(*) FROM search_index WHERE search_index MATCH 'pil*'`, &hits)
			if hits != 1 {
				t.Errorf("search hits = %d", hits)
			}
			// Scans from before migration 3 were all an admin's.
			var by string
			row(t, d, `SELECT triggered_by FROM scans WHERE id = '`+fxScan+`'`, &by)
			if by != "manual" {
				t.Errorf("level 1 scan triggered_by = %q, want manual", by)
			}
			for table, want := range map[string]int{"sessions": 1, "devices": 1, "library_folders": 1, "user_library_access": 1, "scan_entries": 1} {
				var n int
				row(t, d, `SELECT count(*) FROM `+table, &n)
				if n != want {
					t.Errorf("%s: %d rows, want %d", table, n, want)
				}
			}
		},
	},
	2: {
		fill: func(t *testing.T, d *sql.DB) {
			execAll(t, d,
				`INSERT INTO play_sessions (id, user_id, session_id, device_id, item_id, media_file_id, mode, audio_stream, capabilities, plan, position_ms, state, created_at, last_seen_at, last_api_at)
				 VALUES ('`+fxPlay+`', '`+fxUser+`', '`+fxSession+`', '`+fxDevice+`', '`+fxEpisode+`', '`+fxFile+`', 'hls', 1, '{}', '{"video":{"copy":true}}', 42000, 'paused', 4000, 4000, 4000)`,
				`INSERT INTO media_keyframes (media_file_id, stream, size, mtime, times, duration_ms, created_at) VALUES ('`+fxFile+`', 0, 12345, 1000, x'00e02e', 1800000, 4000)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var state, plan string
			var pos int
			row(t, d, `SELECT state, plan, position_ms FROM play_sessions WHERE id = '`+fxPlay+`'`, &state, &plan, &pos)
			if state != "paused" || plan != `{"video":{"copy":true}}` || pos != 42000 {
				t.Errorf("play session state=%q plan=%q pos=%d", state, plan, pos)
			}
			var times []byte
			row(t, d, `SELECT times FROM media_keyframes WHERE media_file_id = '`+fxFile+`'`, &times)
			if string(times) != "\x00\xe0\x2e" {
				t.Errorf("keyframes = %x", times)
			}
		},
	},
	3: {
		fill: func(t *testing.T, d *sql.DB) {
			execAll(t, d,
				// A scan the file watcher started.
				`INSERT INTO scans (id, library_id, state, triggered_by, created_at) VALUES ('`+fxWatchScan+`', '`+fxLibrary+`', 'done', 'watch', 5000)`,
			)
			// Sign-in without OIDC: a passkey of the level-1 user, a live
			// email code, a sign-in ceremony and an approved pairing.
			execAll(t, d,
				`INSERT INTO passkeys (id, user_id, credential_id, public_key, name, aaguid, sign_count, transports, attestation_format, user_verified, backup_eligible, backup_state, created_at, last_used_at)
				 VALUES ('`+fxPasskey+`', '`+fxUser+`', x'0102', x'a501', 'Phone', x'00000000000000000000000000000000', 7, 'internal,hybrid', 'none', 1, 1, 1, 6000, 7000)`,
				`INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at) VALUES (x'0102', 'ada@example.com', x'aa', 2, 0, 6000, 9999999999999)`,
				`INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at) VALUES (x'0304', 'ada@example.com', x'', 5, 1, 6000, 9999999999999)`,
				`INSERT INTO passkey_ceremonies (id, kind, user_id, state, requester, created_at, expires_at) VALUES ('`+fxCeremony+`', 'register', '`+fxUser+`', x'7b7d', '192.0.2.1', 6000, 9999999999999)`,
				`INSERT INTO pairings (id, device_code_hash, user_code_hmac, device_name, device_platform, app_version, requested_ip, requester, state, user_id, created_at, expires_at)
				 VALUES ('`+fxPairing+`', x'bb', x'cc', 'TV', 'tvos', '1.0', '192.0.2.1', '192.0.2.1', 'approved', '`+fxUser+`', 6000, 9999999999999)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var by string
			row(t, d, `SELECT triggered_by FROM scans WHERE id = '`+fxWatchScan+`'`, &by)
			if by != "watch" {
				t.Errorf("watch scan triggered_by = %q", by)
			}
			var (
				name  string
				count int64
			)
			row(t, d, `SELECT name || ':' || transports, sign_count FROM passkeys WHERE id = '`+fxPasskey+`' AND user_id = '`+fxUser+`'`, &name, &count)
			if name != "Phone:internal,hybrid" || count != 7 {
				t.Errorf("passkey = %q %d", name, count)
			}
			// The level-1 session came from OIDC, the only sign-in before
			// migration 3.
			var method string
			row(t, d, `SELECT sign_in_method FROM sessions WHERE id = '`+fxSession+`'`, &method)
			if method != "oidc" {
				t.Errorf("level 1 session sign_in_method = %q, want oidc", method)
			}
			// An email code is keyed by its start's request hash; a dead
			// one is a tombstone that still counts toward the ceilings.
			var addr string
			var tries int
			row(t, d, `SELECT email, attempts FROM email_codes WHERE request_hash = x'0102' AND dead = 0`, &addr, &tries)
			if addr != "ada@example.com" || tries != 2 {
				t.Errorf("email code = %q %d", addr, tries)
			}
			if _, err := d.ExecContext(context.Background(), `INSERT INTO email_codes (request_hash, email, code_hmac, created_at, expires_at) VALUES (x'0102', 'b@example.com', x'bb', 1, 2)`); err == nil {
				t.Error("two email codes with one request hash")
			}
			if _, err := d.ExecContext(context.Background(), `INSERT INTO email_codes (request_hash, email, code_hmac, dead, created_at, expires_at) VALUES (x'0506', 'b@example.com', x'bb', 2, 1, 2)`); err == nil {
				t.Error("an email code with dead = 2")
			}
			for table, want := range map[string]int{"email_codes": 2, "passkey_ceremonies": 1, "pairings": 1} {
				var n int
				row(t, d, `SELECT count(*) FROM `+table, &n)
				if n != want {
					t.Errorf("%s rows = %d, want %d", table, n, want)
				}
			}
		},
	},
	4: {
		fill: func(t *testing.T, d *sql.DB) {
			// The level-2 index has no byte counts; a new one does.
			execAll(t, d,
				`INSERT INTO media_keyframes (media_file_id, stream, size, mtime, times, duration_ms, gop_bytes, created_at) VALUES ('`+fxFile+`', 1, 12345, 1000, x'00e02e', 1800000, x'0a14', 8000)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var old, cur []byte
			row(t, d, `SELECT gop_bytes FROM media_keyframes WHERE media_file_id = '`+fxFile+`' AND stream = 0`, &old)
			row(t, d, `SELECT gop_bytes FROM media_keyframes WHERE media_file_id = '`+fxFile+`' AND stream = 1`, &cur)
			if old != nil || string(cur) != "\x0a\x14" {
				t.Errorf("gop_bytes: level 2 index %x, new index %x", old, cur)
			}
		},
	},
	5: {
		fill: func(t *testing.T, d *sql.DB) {
			// A DivX file probed with the B-frame flag stays probed.
			execAll(t, d,
				`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, container, duration_ms, probe, probed_at, added_at)
				 VALUES ('`+fxDivX+`', '`+fxLibrary+`', '`+fxFolder+`', '`+fxEpisode+`', 'Show/S01E01.avi', '1:3', 100, 1000, 'avi', 1800000,
				         '{"video":[{"codec":"mpeg4","b_frames":false}]}', 9000, 9000)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var at sql.NullInt64
			row(t, d, `SELECT probed_at FROM media_files WHERE id = '`+fxDivX+`'`, &at)
			if at.Int64 != 9000 {
				t.Errorf("DivX file with b_frames: probed_at %v", at)
			}
		},
	},
	6: {
		fill: func(t *testing.T, d *sql.DB) {
			// A ready grant on level 1's file, made by level 1's session.
			execAll(t, d,
				`INSERT INTO downloads (id, user_id, device_id, auth_session_id, item_id, media_file_id, file_size, file_mtime, level, audio_mode,
				   dynamic_range, capabilities, plan, state, total_segments, estimated_bytes, created_at, expires_at)
				 VALUES ('`+fxDownload+`', '`+fxUser+`', '`+fxDevice+`', '`+fxSession+`', '`+fxEpisode+`', '`+fxFile+`', 12345, 1000, 'highest', 'lossless',
				   'source', '{}', '{"segments":{"starts_ms":[0]}}', 'ready', 1, 999, 5000, 9000000000000)`,
				// Its own user, so level 1's check of migration 6's backfill
				// holds whatever level the upgrade starts from.
				`INSERT INTO users (id, display_name, may_download, created_at, updated_at) VALUES ('`+fxUser6+`', 'Bea', 0, 6000, 6000)`,
				`INSERT INTO user_data (user_id, item_id, played, play_count, position_ms, last_played_at, progress_at, updated_at)
				 VALUES ('`+fxUser6+`', '`+fxEpisode+`', 0, 1, 60000, 5000, 6000, 6000)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var state, plan string
			var segs, served int
			row(t, d, `SELECT state, plan, total_segments, master_served FROM downloads WHERE id = '`+fxDownload+`'`, &state, &plan, &segs, &served)
			if state != "ready" || plan != `{"segments":{"starts_ms":[0]}}` || segs != 1 || served != 0 {
				t.Errorf("download state=%q plan=%q segments=%d served=%d", state, plan, segs, served)
			}
			var may, progressAt int
			row(t, d, `SELECT may_download FROM users WHERE id = '`+fxUser6+`'`, &may)
			row(t, d, `SELECT progress_at FROM user_data WHERE user_id = '`+fxUser6+`' AND item_id = '`+fxEpisode+`'`, &progressAt)
			if may != 0 || progressAt != 6000 {
				t.Errorf("may_download=%d progress_at=%d", may, progressAt)
			}
		},
	},
	7: {
		fill: func(t *testing.T, d *sql.DB) {
			execAll(t, d,
				`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, container, duration_ms, probe, probed_at, added_at)
				 VALUES ('`+fxHEVC+`', '`+fxLibrary+`', '`+fxFolder+`', '`+fxEpisode+`', 'Show/S01E01.hevc.mkv', '1:4', 100, 1000, 'mkv', 1800000,
				         '{"video":[{"codec":"hevc","hevc":{"profile_idc":1,"level_idc":120}}]}', 9000, 9000)`,
			)
		},
		check: func(t *testing.T, d *sql.DB) {
			var at sql.NullInt64
			row(t, d, `SELECT probed_at FROM media_files WHERE id = '`+fxHEVC+`'`, &at)
			if at.Int64 != 9000 {
				t.Errorf("HEVC file with its configuration: probed_at %v", at)
			}
		},
	},
}

// fxDownload is level 6's download grant, fxUser6 its user who may not
// download.
const (
	fxDownload = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	fxUser6    = "12121212-1212-4212-8212-121212121212"
)

// fxHEVC is level 7's HEVC file, probed with its configuration.
const fxHEVC = "abababab-abab-4bab-8bab-abababababab"

// fxWatchScan is level 3's scan, started by the file watcher.
const fxWatchScan = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

// Level 3's sign-in rows.
const (
	fxPasskey  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	fxCeremony = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	fxPairing  = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
)

// TestUpgradeFromEveryLevel builds a database at every earlier schema
// version the way the releases at those versions did (migrate, then write
// that version's rows; repeat), upgrades it with Open, and checks the data
// and that the schema is exactly a fresh database's.
func TestUpgradeFromEveryLevel(t *testing.T) {
	ctx := context.Background()
	head := HeadVersion()
	for v := 1; v <= head; v++ {
		if levels[v].fill == nil {
			t.Fatalf("migration %d has no entry in levels: add rows and a check for it", v)
		}
	}
	fresh, err := Open(ctx, filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	want := schemaOf(t, fresh)
	fresh.Close()

	for from := 1; from < head; from++ {
		t.Run(fmt.Sprintf("from_%04d", from), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cuemarkd.db")
			for v := 1; v <= from; v++ {
				d, err := OpenAt(ctx, path, v)
				if err != nil {
					t.Fatalf("open at %d: %v", v, err)
				}
				if got, _ := SchemaVersion(ctx, d); got != v {
					t.Fatalf("OpenAt(%d) left version %d", v, got)
				}
				levels[v].fill(t, d)
				d.Close()
			}
			d, err := Open(ctx, path)
			if err != nil {
				t.Fatalf("upgrade from %d: %v", from, err)
			}
			defer d.Close()
			if got, _ := SchemaVersion(ctx, d); got != head {
				t.Fatalf("after upgrade: version %d, want %d", got, head)
			}
			checkHistory(t, d)
			checkIntegrity(t, d)
			if got := schemaOf(t, d); got != want {
				t.Errorf("upgraded schema differs from a fresh database:\n%s", lineDiff(want, got))
			}
			for v := 1; v <= from; v++ {
				levels[v].check(t, d)
			}
			// The upgraded database takes the new level's rows too.
			for v := from + 1; v <= head; v++ {
				levels[v].fill(t, d)
				levels[v].check(t, d)
			}
		})
	}
}

// TestOpenRefusesNewerSchema: a database a newer binary has migrated is
// refused before anything is applied, and the file is left byte for byte
// as it was.
func TestOpenRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := newerDatabase(t)
	before := fileSum(t, path)

	d, err := Open(ctx, path)
	if err == nil {
		d.Close()
		t.Fatal("Open accepted a database from a newer binary")
	}
	if !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("err = %v, want ErrNewerSchema", err)
	}
	msg := err.Error()
	for _, s := range []string{fmt.Sprintf("schema version %d", HeadVersion()+1), fmt.Sprintf("knows only %d", HeadVersion()), "refusing"} {
		if !strings.Contains(msg, s) {
			t.Errorf("error %q does not say %q", msg, s)
		}
	}
	if after := fileSum(t, path); after != before {
		t.Error("the refused database file changed")
	}
	// Nothing waits in a WAL to be checkpointed into it later either.
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() > 0 {
		t.Errorf("the refused open left a %d-byte WAL", st.Size())
	}
	// Still refused, still unchanged, on a second try.
	if _, err := Open(ctx, path); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("second open: %v", err)
	}
	if after := fileSum(t, path); after != before {
		t.Error("the refused database file changed on the second open")
	}
}

// TestOpenRefusesForeignSchema: a migration recorded under this binary's
// number with another name (another build's schema) is refused.
func TestOpenRefusesForeignSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cuemarkd.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, d, `UPDATE schema_migrations SET name = '0002_something_else.sql' WHERE version = 2`)
	d.Close()
	if _, err := Open(ctx, path); !errors.Is(err, ErrForeignSchema) {
		t.Fatalf("err = %v, want ErrForeignSchema", err)
	}
}

// TestOpenExistingLeavesDatabaseAlone: the backup's open neither creates a
// missing database nor migrates an old one.
func TestOpenExistingLeavesDatabaseAlone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	if d, err := OpenExisting(ctx, missing); err == nil {
		d.Close()
		t.Fatal("OpenExisting opened a missing database")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExisting created %s: %v", missing, err)
	}

	old := filepath.Join(dir, "old.db")
	d, err := OpenAt(ctx, old, 1)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = OpenExisting(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, err := SchemaVersion(ctx, d); err != nil || v != 1 {
		t.Fatalf("version = %d, %v; want 1", v, err)
	}
}

// newerDatabase returns a database at head plus one unknown migration, as
// a newer binary would leave it (closed, WAL checkpointed).
func newerDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cuemarkd.db")
	d, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, d,
		fmt.Sprintf(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (%d, '%04d_from_the_future.sql', 1)`, HeadVersion()+1, HeadVersion()+1),
		`CREATE TABLE from_the_future (id TEXT PRIMARY KEY) STRICT`,
	)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileSum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func checkHistory(t *testing.T, d *sql.DB) {
	t.Helper()
	ms, err := migrations(SQLite)
	if err != nil {
		t.Fatal(err)
	}
	got, err := recorded(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(ms) {
		t.Fatalf("schema_migrations has %d rows, want %d", len(got), len(ms))
	}
	for i := range ms {
		if got[i].version != ms[i].version || got[i].name != ms[i].name {
			t.Errorf("schema_migrations row %d = %d %q, want %d %q", i, got[i].version, got[i].name, ms[i].version, ms[i].name)
		}
	}
}

func checkIntegrity(t *testing.T, d *sql.DB) {
	t.Helper()
	var res string
	row(t, d, `PRAGMA integrity_check`, &res)
	if res != "ok" {
		t.Errorf("integrity_check: %s", res)
	}
	rows, err := d.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Error("foreign_key_check reports violations")
	}
}

// schemaOf describes the schema structurally (columns, indexes, foreign
// keys per table; trigger and view definitions), so a table that a
// migration altered compares equal to one created fresh even though
// SQLite stores different CREATE text for the two.
func schemaOf(t *testing.T, d *sql.DB) string {
	t.Helper()
	var lines []string
	add := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }
	objs := queryStrings(t, d, `SELECT type || ' ' || name FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	for _, o := range objs {
		add("%s", o)
	}
	for _, tbl := range queryStrings(t, d, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`) {
		rows, err := d.Query(`SELECT name, type, "notnull", COALESCE(dflt_value, '<null>'), pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid`, tbl)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name, typ, dflt string
			var notnull, pk, hidden int
			if err := rows.Scan(&name, &typ, &notnull, &dflt, &pk, &hidden); err != nil {
				t.Fatal(err)
			}
			add("%s column %s %s notnull=%d default=%s pk=%d hidden=%d", tbl, name, typ, notnull, dflt, pk, hidden)
		}
		rows.Close()
		for _, fk := range queryStrings(t, d, `SELECT "table" || '(' || COALESCE("to", '') || ') from ' || "from" || ' on update ' || on_update || ' on delete ' || on_delete FROM pragma_foreign_key_list(?) ORDER BY id, seq`, tbl) {
			add("%s fk %s", tbl, fk)
		}
		for _, idx := range queryStrings(t, d, `SELECT name || ' unique=' || "unique" || ' origin=' || origin || ' partial=' || partial FROM pragma_index_list(?) ORDER BY name`, tbl) {
			add("%s index %s", tbl, idx)
		}
		var wr, strict int
		row(t, d, `SELECT wr, strict FROM pragma_table_list WHERE name = '`+tbl+`'`, &wr, &strict)
		add("%s withoutrowid=%d strict=%d", tbl, wr, strict)
	}
	// Index definitions (expressions and WHERE clauses) and triggers/views
	// are created verbatim by their migration, so their text is compared.
	for _, s := range queryStrings(t, d, `SELECT name || ': ' || sql FROM sqlite_schema WHERE type IN ('index', 'trigger', 'view') AND sql IS NOT NULL ORDER BY name`) {
		add("%s", strings.Join(strings.Fields(s), " "))
	}
	return strings.Join(lines, "\n")
}

func lineDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	var out []string
	for _, l := range w {
		if !slices.Contains(g, l) {
			out = append(out, "- "+l)
		}
	}
	for _, l := range g {
		if !slices.Contains(w, l) {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out, "\n")
}

func queryStrings(t *testing.T, d *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := d.Query(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func execAll(t *testing.T, d *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func row(t *testing.T, d *sql.DB, q string, dest ...any) {
	t.Helper()
	if err := d.QueryRow(q).Scan(dest...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// TestReprobeMPEG4: migration 5 makes the next scan probe again exactly the
// files whose stored probe has MPEG-4 Part 2 video without the B-frame flag.
func TestReprobeMPEG4(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cuemarkd.db")
	for v := 1; v <= 4; v++ {
		d, err := OpenAt(ctx, path, v)
		if err != nil {
			t.Fatal(err)
		}
		levels[v].fill(t, d)
		if v == 4 {
			for i, probe := range []string{
				`{"video":[{"codec":"mpeg4","profile":"Advanced Simple Profile"}]}`,
				`{"video":[{"codec":"h264"},{"codec":"mpeg4"}]}`,
				`{"video":[{"codec":"mpeg4","b_frames":true}]}`,
				`{"video":[{"codec":"h264"}]}`,
				`{}`,
			} {
				execAll(t, d, fmt.Sprintf(`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, container, duration_ms, probe, probed_at, added_at)
					VALUES ('cccccccc-cccc-4ccc-8ccc-00000000000%d', '%s', '%s', '%s', 'f%d.avi', 'k%d', 1, 1, 'avi', 1, '%s', 5000, 5000)`,
					i, fxLibrary, fxFolder, fxEpisode, i, i, probe))
			}
		}
		d.Close()
	}
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i, want := range []bool{true, true, false, false, false} {
		var at sql.NullInt64
		row(t, d, fmt.Sprintf(`SELECT probed_at FROM media_files WHERE id = 'cccccccc-cccc-4ccc-8ccc-00000000000%d'`, i), &at)
		if reprobe := !at.Valid; reprobe != want {
			t.Errorf("file %d: probed_at %v, want re-probe %v", i, at, want)
		}
	}
}

// TestReprobeHEVC: migration 7 makes the next scan probe again exactly the
// files whose stored probe has HEVC video without its configuration.
func TestReprobeHEVC(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cuemarkd.db")
	for v := 1; v <= 6; v++ {
		d, err := OpenAt(ctx, path, v)
		if err != nil {
			t.Fatal(err)
		}
		levels[v].fill(t, d)
		if v == 6 {
			for i, probe := range []string{
				`{"video":[{"codec":"hevc","profile":"Main 10"}]}`,
				`{"video":[{"codec":"h264"},{"codec":"hevc"}]}`,
				`{"video":[{"codec":"hevc","hevc":{"profile_idc":2}}]}`,
				`{"video":[{"codec":"h264"}]}`,
				`{"video":null}`,
				`{}`,
			} {
				execAll(t, d, fmt.Sprintf(`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, container, duration_ms, probe, probed_at, added_at)
					VALUES ('dddddddd-dddd-4ddd-8ddd-00000000000%d', '%s', '%s', '%s', 'h%d.mkv', 'h%d', 1, 1, 'mkv', 1, '%s', 5000, 5000)`,
					i, fxLibrary, fxFolder, fxEpisode, i, i, probe))
			}
		}
		d.Close()
	}
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i, want := range []bool{true, true, false, false, false, false} {
		var at sql.NullInt64
		row(t, d, fmt.Sprintf(`SELECT probed_at FROM media_files WHERE id = 'dddddddd-dddd-4ddd-8ddd-00000000000%d'`, i), &at)
		if reprobe := !at.Valid; reprobe != want {
			t.Errorf("file %d: probed_at %v, want re-probe %v", i, at, want)
		}
	}
	// Level 1's file (an empty probe) and level 5's DivX file are left alone.
	var at sql.NullInt64
	row(t, d, `SELECT probed_at FROM media_files WHERE id = '`+fxDivX+`'`, &at)
	if at.Int64 != 9000 {
		t.Errorf("DivX file: probed_at %v", at)
	}
}
