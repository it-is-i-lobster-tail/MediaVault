// Package host serves the built web app (webApp/client's dist directory):
// the admin console under /admin and the media pages everywhere else. It
// serves files only; every API call the pages make goes to the APIs on the
// same origin.
package host

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
)

// policy lets a page load and call only its own origin. blob: is for
// artwork and audio the pages fetch with their session and hand to an
// element.
const policy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; font-src 'self'; connect-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// Handler serves the web app from dir.
type Handler struct {
	root *os.Root
}

// Open checks that dir holds a build of both pages and returns its handler.
func Open(dir string) (*Handler, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, page := range []string{"index.html", "admin/index.html"} {
		if st, err := root.Stat(page); err != nil || !st.Mode().IsRegular() {
			root.Close()
			return nil, errors.New(page + " is missing: build webApp/client first")
		}
	}
	return &Handler{root}, nil
}

// Close releases the directory.
func (h *Handler) Close() error { return h.root.Close() }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", policy)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Cross-Origin-Opener-Policy", "same-origin")
	hd.Set("Cross-Origin-Resource-Policy", "same-origin")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hd.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := path.Clean("/" + r.URL.Path)
	name := strings.TrimPrefix(p, "/")
	switch {
	case strings.HasPrefix(p, "/assets/"):
		// Built assets carry a content hash in their name, so a name's
		// bytes never change; a missing one is a 404, never a page.
		if !h.file(w, r, name, "public, max-age=31536000, immutable") {
			http.NotFound(w, r)
		}
	case path.Ext(p) != "" && h.file(w, r, name, "no-cache"):
	case p == "/admin" || strings.HasPrefix(p, "/admin/"):
		h.file(w, r, "admin/index.html", "no-cache")
	default:
		h.file(w, r, "index.html", "no-cache")
	}
}

// file serves one regular file of the build, reporting whether it exists.
func (h *Handler) file(w http.ResponseWriter, r *http.Request, name, cache string) bool {
	if name == "" || !fs.ValidPath(name) {
		return false
	}
	f, err := h.root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	w.Header().Set("Cache-Control", cache)
	http.ServeContent(w, r, name, st.ModTime(), f)
	return true
}
