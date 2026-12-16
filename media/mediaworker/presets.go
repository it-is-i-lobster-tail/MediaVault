package mediaworker

import "sort"

// MaxGPUTranscodesLimit is the highest Config.MaxGPUTranscodes; the video
// server's configuration refuses more (a test there holds the two equal).
const MaxGPUTranscodesLimit = maxGPUTranscodesLimit

// X264PresetNames are the presets Config.X264Preset accepts, sorted.
func X264PresetNames() []string { return sortedKeys(x264Presets) }

// NVENCPresetNames are the presets the NVENC preset setting accepts, sorted.
func NVENCPresetNames() []string { return sortedKeys(nvencPresets) }

// HWAccelModeNames are the values Config.HWAccel accepts, sorted.
func HWAccelModeNames() []string {
	m := []string{HWAccelAuto, HWAccelNone, HWAccelNVIDIA, HWAccelVAAPI, HWAccelVideoToolbox}
	sort.Strings(m)
	return m
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
