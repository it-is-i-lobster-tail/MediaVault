package console

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// The compiled React app (console/, `npm run build`) is written to
// assets/dist and embedded at build time. Without a build, the console
// serves assets/placeholder.html so `go build ./...` always works.
//
//go:embed all:assets
var embedded embed.FS

// Assets is the static file set the console serves.
type Assets struct {
	index []byte
	files map[string][]byte // "/assets/<name>" and root files
	Built bool
}

// LoadAssets reads the embedded build, or the placeholder.
func LoadAssets() (*Assets, error) {
	return loadAssets(embedded)
}

func loadAssets(fsys fs.FS) (*Assets, error) {
	a := &Assets{files: map[string][]byte{}}
	if b, e := fs.ReadFile(fsys, "assets/dist/index.html"); e == nil {
		a.index, a.Built = b, true
	} else {
		b, e := fs.ReadFile(fsys, "assets/placeholder.html")
		if e != nil {
			return nil, e
		}
		a.index = b
	}
	if a.Built {
		e := fs.WalkDir(fsys, "assets/dist", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || p == "assets/dist/index.html" {
				return err
			}
			b, e := fs.ReadFile(fsys, p)
			if e != nil {
				return e
			}
			a.files["/"+strings.TrimPrefix(p, "assets/dist/")] = b
			return nil
		})
		if e != nil {
			return nil, e
		}
	}
	return a, nil
}

var contentTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".ico":   "image/x-icon",
	".woff2": "font/woff2",
	".txt":   "text/plain; charset=utf-8",
	".json":  "application/json",
}

// spaRoutes are the client-side screens; each serves index.html. Anything
// else that is not a known file is 404.
var spaRoutes = map[string]bool{
	"/": true, "/signin": true, "/libraries": true, "/accounts": true, "/devices": true,
	"/permissions": true, "/podcasts": true, "/downloads": true, "/audit": true,
}

func isSPARoute(p string) bool {
	if spaRoutes[p] {
		return true
	}
	// /accounts/<label>
	if rest, ok := strings.CutPrefix(p, "/accounts/"); ok {
		return reLabel.MatchString(rest)
	}
	return false
}

// serve writes a static response; it reports false when p is unknown.
func (a *Assets) serve(w http.ResponseWriter, r *http.Request, p string) bool {
	if isSPARoute(p) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		w.WriteHeader(200)
		if r.Method != http.MethodHead {
			_, _ = w.Write(a.index)
		}
		return true
	}
	b, ok := a.files[p]
	if !ok {
		return false
	}
	ct, ok := contentTypes[path.Ext(p)]
	if !ok {
		return false
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	if strings.HasPrefix(p, "/assets/") {
		// Vite names these by content hash.
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(200)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
	return true
}
