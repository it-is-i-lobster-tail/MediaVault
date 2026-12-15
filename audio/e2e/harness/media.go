//go:build neptone_system

package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Lab paths: E2E_LAB/lab-music/music (library lab-music) and
// E2E_LAB/lab-hostile/{books,music} (library lab-hostile). Only the library
// scenarios mutate them; everything else uses the fixture copy read-only.

// LabPath joins a path under E2E_LAB.
func (h *H) LabPath(rel string) string { return filepath.Join(h.Env.Lab, filepath.FromSlash(rel)) }

// MediaPath joins a path under the fixture library copy.
func (h *H) MediaPath(rel string) string {
	return filepath.Join(h.Env.MediaRoot, filepath.FromSlash(rel))
}

// PutFile writes a media file (world-readable, like the fixtures).
func (h *H) PutFile(path string, b []byte) {
	h.T.Helper()
	if e := os.MkdirAll(filepath.Dir(path), 0o755); e != nil {
		h.T.Fatal(e)
	}
	_ = os.Chmod(path, 0o644)
	if e := os.WriteFile(path, b, 0o644); e != nil {
		h.T.Fatal(e)
	}
	_ = os.Chmod(path, 0o444)
}

// CopyFile copies src to dst (directories created, mode 0444).
func (h *H) CopyFile(src, dst string) {
	h.T.Helper()
	in, e := os.Open(src)
	if e != nil {
		h.T.Fatal(e)
	}
	defer in.Close()
	if e = os.MkdirAll(filepath.Dir(dst), 0o755); e != nil {
		h.T.Fatal(e)
	}
	_ = os.Chmod(dst, 0o644)
	out, e := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if e != nil {
		h.T.Fatal(e)
	}
	if _, e = io.Copy(out, in); e != nil {
		h.T.Fatal(e)
	}
	if e = out.Close(); e != nil {
		h.T.Fatal(e)
	}
	_ = os.Chmod(dst, 0o444)
}

// MoveFile renames within the library tree (atomic, like a publisher).
func (h *H) MoveFile(src, dst string) {
	h.T.Helper()
	if e := os.MkdirAll(filepath.Dir(dst), 0o755); e != nil {
		h.T.Fatal(e)
	}
	if e := os.Rename(src, dst); e != nil {
		h.T.Fatal(e)
	}
}

// RemoveFile deletes a media file.
func (h *H) RemoveFile(path string) {
	h.T.Helper()
	_ = os.Chmod(filepath.Dir(path), 0o755)
	if e := os.Remove(path); e != nil && !os.IsNotExist(e) {
		h.T.Fatal(e)
	}
}

// FileSHA256 hashes a file.
func (h *H) FileSHA256(path string) string {
	h.T.Helper()
	f, e := os.Open(path)
	if e != nil {
		h.T.Fatal(e)
	}
	defer f.Close()
	s := sha256.New()
	if _, e = io.Copy(s, f); e != nil {
		h.T.Fatal(e)
	}
	return hex.EncodeToString(s.Sum(nil))
}

// Ffmpeg runs the toolbox's ffmpeg (Debian's full build, with the encoders
// production leaves out) with E2E_LAB mounted at /lab. Paths in args refer
// to /lab/...; the toolbox runs networkless as the host user.
func (h *H) Ffmpeg(args ...string) {
	h.T.Helper()
	full := append([]string{"ffmpeg", "-nostdin", "-v", "error", "-y"}, args...)
	out, code := h.Tool(h.Image("toolbox"), "none", []string{h.Env.Lab + ":/lab"}, full...)
	if code != 0 {
		h.T.Fatalf("ffmpeg %s: exit %d\n%s", strings.Join(args, " "), code, out)
	}
}

// Ffprobe returns ffprobe JSON for a /lab path.
func (h *H) Ffprobe(path string) string {
	h.T.Helper()
	out, code := h.Tool(h.Image("toolbox"), "none", []string{h.Env.Lab + ":/lab"}, "ffprobe", "-v", "error", "-of", "json", "-show_format", "-show_streams", path)
	if code != 0 {
		h.T.Fatalf("ffprobe %s: %s", path, out)
	}
	return out
}
