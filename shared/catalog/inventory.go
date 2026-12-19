package catalog

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const InventoryFile = "audio-inventory.json"

type Folder struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Root   string `json:"root"`
	Path   string `json:"path"`
	Marker string `json:"marker"`
}

// Resolve rejects symlinks in the binding itself. Files under it are
// subsequently opened through os.Root by the scanner and media handlers.
func (f Folder) Resolve(roots map[string]string) (string, error) {
	base := roots[f.Root]
	bad := errors.New("invalid scan folder")
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || base == "/" || !fs.ValidPath(f.Path) || strings.ContainsAny(f.Path, "\\\x00") {
		return "", bad
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", bad
	}
	defer root.Close()
	part := ""
	for _, seg := range strings.Split(f.Path, "/") {
		part = filepath.Join(part, seg)
		st, err := root.Lstat(part)
		if err != nil || !st.IsDir() {
			return "", bad
		}
	}
	return filepath.Join(base, f.Path), nil
}

func ReadInventory(exchange string) ([]Folder, error) {
	r, err := os.OpenRoot(exchange)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := OpenRegular(r, InventoryFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8<<20+1))
	var entries []Folder
	if err != nil || len(b) > 8<<20 || json.Unmarshal(b, &entries) != nil {
		return nil, errors.New("invalid inventory")
	}
	for _, v := range entries {
		if !ValidLibraryID(v.ID) || v.Marker == "" || (v.Kind != "music" && v.Kind != "audiobook") {
			return nil, errors.New("invalid inventory entry")
		}
	}
	return entries, nil
}
