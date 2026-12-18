package config

import (
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Download levels, in the API's DownloadLevel order.
var DownloadLevels = []string{"highest", "high", "medium", "low"}

// Downloads configures download grants (MEDIAVAULT_VIDEO_DOWNLOADS*).
type Downloads struct {
	// Enabled offers downloads at all (MEDIAVAULT_VIDEO_DOWNLOADS). Turning it
	// off revokes every live grant at start-up.
	Enabled bool
	// Levels are the levels offered, in DownloadLevels order
	// (MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS).
	Levels []string
	// LossyHDR offers the encoded levels of HDR sources
	// (MEDIAVAULT_VIDEO_DOWNLOADS_LOSSY_HDR).
	LossyHDR bool
	// MaxPerDevice caps the live grants of one device
	// (MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE).
	MaxPerDevice int
	// Lifetime is a grant's life from its creation or renewal
	// (MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME).
	Lifetime time.Duration
}

// Download defaults and limits.
const (
	DefaultDownloadsMaxPerDevice = 200
	MaxDownloadsMaxPerDevice     = 10_000
	DefaultDownloadsLifetime     = 720 * time.Hour
	MinDownloadsLifetime         = time.Hour
	MaxDownloadsLifetime         = 8760 * time.Hour
)

// DefaultDownloads is the configuration with every variable unset.
func DefaultDownloads() Downloads {
	return Downloads{
		Enabled: true, Levels: slices.Clone(DownloadLevels), LossyHDR: true,
		MaxPerDevice: DefaultDownloadsMaxPerDevice, Lifetime: DefaultDownloadsLifetime,
	}
}

// loadDownloads reads the download variables, reporting every problem
// through add.
func loadDownloads(get func(string) string, add func(error)) Downloads {
	d := DefaultDownloads()
	boolean := func(name string, dst *bool) {
		v := get(name)
		if v == "" {
			return
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			add(errf(name, "want true or false, got %q", v))
			return
		}
		*dst = b
	}
	boolean("MEDIAVAULT_VIDEO_DOWNLOADS", &d.Enabled)
	boolean("MEDIAVAULT_VIDEO_DOWNLOADS_LOSSY_HDR", &d.LossyHDR)
	if v := get("MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS"); v != "" {
		seen := map[string]bool{}
		ok := true
		for _, l := range strings.Split(v, ",") {
			l = strings.TrimSpace(l)
			switch {
			case !slices.Contains(DownloadLevels, l):
				add(errf("MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS", "want a comma-separated list of %s, got %q", strings.Join(DownloadLevels, ", "), l))
				ok = false
			case seen[l]:
				add(errf("MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS", "%q is listed twice", l))
				ok = false
			}
			seen[l] = true
		}
		if ok {
			// Canonical order, whatever order they were listed in.
			d.Levels = slices.DeleteFunc(slices.Clone(DownloadLevels), func(l string) bool { return !seen[l] })
		}
	}
	if v := get("MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxDownloadsMaxPerDevice {
			add(errf("MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE", "want an integer from 1 to %d, got %q", MaxDownloadsMaxPerDevice, v))
		} else {
			d.MaxPerDevice = n
		}
	}
	if v := get("MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME"); v != "" {
		t, err := time.ParseDuration(v)
		switch {
		case err != nil:
			add(errf("MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME", "want a duration such as 720h, got %q", v))
		case t < MinDownloadsLifetime || t > MaxDownloadsLifetime:
			add(errf("MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME", "want a duration from %s to %s, got %q", MinDownloadsLifetime, MaxDownloadsLifetime, v))
		default:
			d.Lifetime = t
		}
	}
	return d
}

// LogValue prints the download settings.
func (d Downloads) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", d.Enabled),
		slog.Any("levels", d.Levels),
		slog.Bool("lossy_hdr", d.LossyHDR),
		slog.Int("max_per_device", d.MaxPerDevice),
		slog.String("lifetime", d.Lifetime.String()),
	)
}

// String prints the download settings on one line.
func (d Downloads) String() string {
	return fmt.Sprintf("enabled=%t levels=%s lossy_hdr=%t max_per_device=%d lifetime=%s",
		d.Enabled, strings.Join(d.Levels, ","), d.LossyHDR, d.MaxPerDevice, d.Lifetime)
}
