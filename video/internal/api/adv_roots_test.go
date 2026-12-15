package api_test

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

type dirPage struct {
	Items []struct {
		Name string `json:"name"`
		Path string `json:"path"`
	} `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

func dirNames(p dirPage) []string {
	var out []string
	for _, i := range p.Items {
		out = append(out, i.Name)
	}
	return out
}

// TestMediaRootListing: the directory browser stays inside its root, lists
// only real, visible folders, and does not disclose what is outside.
func TestMediaRootListing(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	mk := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(root, "Movies", "Alien (1979)"))
	mk(filepath.Join(root, "Shows"))
	mk(filepath.Join(root, ".hidden"))
	mk(filepath.Join(root, "Movies", ".secret"))
	mk(filepath.Join(root, "@eaDir"))
	mk(filepath.Join(root, "lost+found"))
	mk(filepath.Join(root, "back\\slash"))
	mk(filepath.Join(outside, "TOP-SECRET-DIR", "deeper"))
	mk(filepath.Join(base, "rootsibling"))
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"link-out": outside, "link-up": base, "link-in": filepath.Join(root, "Shows"), "link-abs": "/etc", "link-rel": "../outside"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "Movies", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	e := newAdvEnv(t, advOpts{roots: []config.Root{{Name: "r", Path: root}}})
	pc := newProblemChecker(t)
	bob, alice, admin := e.personas()

	list := func(tok, rootName, path string) (result, dirPage) {
		target := "/api/v1/admin/media-roots/" + rootName + "/directories"
		if path != "\x00none" {
			target += "?path=" + url.QueryEscape(path)
		}
		r := pc.call(e, "list "+truncate(path, 40), "GET", target, tok, nil, nil)
		var p dirPage
		if r.status == 200 {
			e.mustJSON(r, 200, &p)
		}
		return r, p
	}

	t.Run("root listing shows only real visible directories", func(t *testing.T) {
		r, p := list(admin.AccessToken, "r", "\x00none")
		if r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		got := strings.Join(dirNames(p), ",")
		if got != "Movies,Shows" {
			t.Errorf("root lists %q, want Movies,Shows (no hidden, junk, files, symlinks)", got)
		}
		if strings.Contains(string(r.body), base) {
			t.Errorf("the listing discloses a host path: %s", r.body)
		}
		_, p = list(admin.AccessToken, "r", "Movies")
		if got := strings.Join(dirNames(p), ","); got != "Alien (1979)" {
			t.Errorf("Movies lists %q: an escaping symlink or hidden dir leaked", got)
		}
		if len(p.Items) == 1 && p.Items[0].Path != "Movies/Alien (1979)" {
			t.Errorf("path %q", p.Items[0].Path)
		}
	})

	t.Run("paths that leave the root", func(t *testing.T) {
		paths := []string{
			"..", "../", "../outside", "../outside/TOP-SECRET-DIR", "../rootsibling", "Movies/../..", "Movies/../../outside", "/", "/etc", "/etc/", base, outside, "//etc", "\\..", "..\\outside",
			"link-out", "link-out/TOP-SECRET-DIR", "link-up", "link-up/outside", "link-abs", "link-rel", "link-rel/TOP-SECRET-DIR", "Movies/escape", "Movies/escape/TOP-SECRET-DIR", "dangling",
			"./../outside", "Movies/./../../outside", "%2e%2e", "%2e%2e%2foutside", "..%2foutside", "....//outside", "..;/outside", "Movies/%2e%2e/%2e%2e/outside", "\x00", "Movies\x00/../..",
			"file.txt", "file.txt/x", "nonexistent", "Movies/nonexistent", ".hidden", "Movies/.secret", "@eaDir", "~", "$HOME", "C:\\", "con", strings.Repeat("a/", 3000), strings.Repeat("a", 5000),
			strings.Repeat("../", 200) + "etc", "Movies/" + strings.Repeat("../", 50) + "outside", "\u202e", "Movies\n", "link-in", "link-in/..", "link-in/../..",
		}
		for _, p := range paths {
			r, pg := list(admin.AccessToken, "r", p)
			body := string(r.body)
			if strings.Contains(body, "TOP-SECRET") || strings.Contains(body, "rootsibling") || strings.Contains(body, "outside") || strings.Contains(body, base) {
				t.Errorf("path %q leaked outside content: %s", truncate(p, 50), truncate(body, 200))
			}
			if r.status >= 500 {
				t.Errorf("path %q: %d", truncate(p, 50), r.status)
			}
			if r.status == 200 {
				// What can legitimately succeed: the root itself and real folders under it.
				ok := map[string]bool{"": true, "Movies": true, "Shows": true}
				clean := filepath.Clean(strings.TrimPrefix(p, "./"))
				if !ok[clean] && clean != "." && clean != "link-in" && clean != "Movies/./../../outside" {
					t.Logf("NOTE path %q listed %v", truncate(p, 50), dirNames(pg))
				}
				for _, it := range pg.Items {
					if strings.Contains(it.Path, "..") || strings.HasPrefix(it.Path, "/") {
						t.Errorf("path %q yields item path %q", truncate(p, 50), it.Path)
					}
				}
			}
		}
		// Symlinks inside the root that stay inside are tolerated only if
		// they do not reach outside; the escaping ones must not list.
		for _, p := range []string{"link-out", "link-up", "link-abs", "link-rel", "Movies/escape"} {
			if r, _ := list(admin.AccessToken, "r", p); r.status == 200 {
				t.Errorf("path %q (a symlink out of the root) was listed", p)
			}
		}
	})

	t.Run("root names", func(t *testing.T) {
		for _, name := range []string{"nope", "R", "..", "%2e%2e", "r%2f..", "r%00", "r%2f", "%2f", "r%20", "r.", "*", strings.Repeat("r", 3000), url.PathEscape(root)} {
			r := pc.call(e, "root "+truncate(name, 20), "GET", "/api/v1/admin/media-roots/"+name+"/directories", admin.AccessToken, nil, nil)
			if r.status == 200 {
				t.Errorf("root %q listed", truncate(name, 30))
			}
			if strings.Contains(string(r.body), root) {
				t.Errorf("root %q: the real path is disclosed", truncate(name, 30))
			}
		}
		var roots struct{ Items []struct{ Name string } }
		e.mustJSON(e.do("GET", "/api/v1/admin/media-roots", admin.AccessToken, nil), 200, &roots)
		if len(roots.Items) != 1 || roots.Items[0].Name != "r" {
			t.Errorf("roots %+v", roots)
		}
		if r := e.do("GET", "/api/v1/admin/media-roots", admin.AccessToken, nil); strings.Contains(string(r.body), base) {
			t.Errorf("the root list discloses a host path: %s", r.body)
		}
	})

	t.Run("non-admins cannot list", func(t *testing.T) {
		for _, tok := range []string{bob.AccessToken, alice.AccessToken, ""} {
			r := e.do("GET", "/api/v1/admin/media-roots/r/directories", tok, nil)
			if r.status != 401 && r.status != 403 {
				t.Errorf("token %.6q: %d", tok, r.status)
			}
		}
	})

	t.Run("library folders are confined the same way", func(t *testing.T) {
		var accepted []string
		for _, p := range []string{"..", "../outside", "/etc", "/", "link-out", "link-out/TOP-SECRET-DIR", "Movies/escape", "Movies/../../outside", "..\\x", "Movies\x00", "nonexistent", "file.txt", ".hidden", "link-in", "Movies/./Alien (1979)", "Movies//Alien (1979)", "Movies/Alien (1979)/"} {
			r := pc.call(e, "create "+truncate(p, 30), "POST", "/api/v1/admin/libraries", admin.AccessToken,
				map[string]any{"name": "L-" + truncate(p, 10), "kind": "movies", "folders": []any{map[string]any{"root": "r", "path": p}}}, nil)
			switch r.status {
			case 201, 200:
				var lib struct {
					ID      string
					Folders []struct{ Root, Path string }
				}
				e.mustJSON(r, r.status, &lib)
				for _, f := range lib.Folders {
					if strings.Contains(f.Path, "..") || strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, "\x00") {
						t.Errorf("folder %q stored as %q", truncate(p, 30), f.Path)
					}
				}
				switch p {
				case "..", "../outside", "/etc", "/", "link-out", "link-out/TOP-SECRET-DIR", "Movies/escape", "Movies/../../outside", "..\\x", "Movies\x00", "nonexistent", "file.txt":
					accepted = append(accepted, p)
				}
			default:
				if r.status != 400 && r.status != 404 && r.status != 409 {
					t.Errorf("create %q: %d %s", truncate(p, 30), r.status, truncate(string(r.body), 120))
				}
			}
		}
		for _, rn := range []string{"nope", "..", "R", ""} {
			r := pc.call(e, "create root "+rn, "POST", "/api/v1/admin/libraries", admin.AccessToken,
				map[string]any{"name": "Z", "kind": "movies", "folders": []any{map[string]any{"root": rn, "path": "."}}}, nil)
			if r.status < 400 {
				t.Errorf("library with root %q accepted", rn)
			}
		}
		if len(accepted) > 0 {
			t.Errorf("POST /admin/libraries accepts folders that are not usable directories inside the root: %q (nonexistent, a file, or a symlink that leaves the root); the scan later finds nothing", accepted)
		}
	})
}
