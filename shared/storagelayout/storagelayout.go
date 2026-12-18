// Package storagelayout says at start-up where each configured directory
// is and which storage tier it belongs on (core/docs/storage-layout.md
// is the table), and warns when a directory that wants fast storage sits
// on the same device as the media. It only logs: a layout is the
// operator's choice, and a server on one disk must still start.
package storagelayout

import (
	"log/slog"
	"strconv"
	"strings"
)

// Tier is the kind of storage a directory belongs on.
type Tier string

const (
	// Fast is NVMe or SSD: databases, artwork, caches, keys, scratch.
	// Small files read at random while a client waits.
	Fast Tier = "fast"
	// Cold is spinning disks or a NAS: the media themselves, read in
	// long runs, and backups.
	Cold Tier = "cold"
)

// Dir is one configured directory.
type Dir struct {
	// Setting names where it is configured (MEDIAVAULT_DATA_DIR,
	// state_dir, ...).
	Setting string
	Path    string
	Tier    Tier
	// Media marks a media root: a fast directory on its device is warned
	// about.
	Media bool
}

// Device identifies the device a directory is on; ok is false where that
// is not known (not Linux, or the directory cannot be opened).
type Device func(path string) (dev uint64, ok bool)

// Log logs every directory with its tier and, on Linux, its device, then
// one warning naming every fast directory that shares a device with a
// media root.
func Log(log *slog.Logger, dirs []Dir) { Check(log, dirs, deviceOf) }

// Check is Log with the device lookup given.
func Check(log *slog.Logger, dirs []Dir, device Device) {
	devs := make([]string, len(dirs))
	known := make([]bool, len(dirs))
	for i, d := range dirs {
		if d.Path == "" {
			continue
		}
		dev, ok := device(d.Path)
		if ok {
			devs[i], known[i] = devString(dev), true
		}
		attrs := []any{"setting", d.Setting, "path", d.Path, "tier", string(d.Tier)}
		if ok {
			attrs = append(attrs, "device", devs[i])
		}
		log.Info("storage directory", attrs...)
	}
	var shared []string
	for i, d := range dirs {
		if d.Tier != Fast || !known[i] {
			continue
		}
		for j, m := range dirs {
			if m.Media && known[j] && devs[j] == devs[i] {
				shared = append(shared, d.Setting+"="+d.Path+" with "+m.Setting+"="+m.Path)
				break
			}
		}
	}
	if len(shared) > 0 {
		log.Warn("fast-tier directories are on the same device as media; artwork, databases and caches will wait behind media reads (core/docs/storage-layout.md)",
			"shared", strings.Join(shared, "; "))
	}
}

// devString prints a device number as major:minor, the way /proc and
// lsblk do.
func devString(dev uint64) string {
	major := (dev >> 8) & 0xfff
	major |= (dev >> 32) &^ 0xfff
	minor := dev & 0xff
	minor |= (dev >> 12) &^ 0xff
	return strconv.FormatUint(major, 10) + ":" + strconv.FormatUint(minor, 10)
}
