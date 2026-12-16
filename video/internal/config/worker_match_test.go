package config_test

import (
	"slices"
	"sort"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// The configuration accepts exactly what the media worker does, so a
// value is refused at start-up rather than by the worker.
func TestWorkerSettingsMatchConfig(t *testing.T) {
	sorted := func(s []string) []string { s = slices.Clone(s); sort.Strings(s); return s }
	if got, want := sorted(config.X264Presets), mediaworker.X264PresetNames(); !slices.Equal(got, want) {
		t.Errorf("x264 presets: config %v, worker %v", got, want)
	}
	if got, want := sorted(config.NVENCPresets), mediaworker.NVENCPresetNames(); !slices.Equal(got, want) {
		t.Errorf("NVENC presets: config %v, worker %v", got, want)
	}
	if got, want := sorted(config.HWAccelModes), mediaworker.HWAccelModeNames(); !slices.Equal(got, want) {
		t.Errorf("hardware modes: config %v, worker %v", got, want)
	}
	if config.MaxGPUTranscodesLimit != mediaworker.MaxGPUTranscodesLimit {
		t.Errorf("GPU transcodes: config %d, worker %d", config.MaxGPUTranscodesLimit, mediaworker.MaxGPUTranscodesLimit)
	}
}
