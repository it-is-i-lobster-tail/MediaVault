package config

import "testing"

func TestLoadWorkerHLS(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.MaxHLSJobs != 0 || w.HLSScratchBytes != 0 {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
		"MEDIAVAULT_MEDIA_MAX_HLS_JOBS": "3", "MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES": "1073741824"}))
	if err != nil || w.MaxHLSJobs != 3 || w.HLSScratchBytes != 1<<30 {
		t.Fatalf("set: %+v %v", w, err)
	}
	for _, c := range []struct{ k, v string }{
		{"MEDIAVAULT_MEDIA_MAX_HLS_JOBS", "0"},
		{"MEDIAVAULT_MEDIA_MAX_HLS_JOBS", "-1"},
		{"MEDIAVAULT_MEDIA_MAX_HLS_JOBS", "1025"},
		{"MEDIAVAULT_MEDIA_MAX_HLS_JOBS", "six"},
		{"MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES", "1000"},
		{"MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES", "4G"},
		{"MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES", "-5"},
	} {
		_, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", c.k: c.v}))
		if !hasVar(err, c.k) {
			t.Errorf("%s=%q: error %v does not name the variable", c.k, c.v, err)
		}
	}
}

func TestLoadWorkerInteractiveAndTotalScratch(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.MaxInteractive != 0 || w.HLSTotalScratchBytes != 0 {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
		"MEDIAVAULT_MEDIA_MAX_INTERACTIVE": "64", "MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES": "67108864"}))
	if err != nil || w.MaxInteractive != 64 || w.HLSTotalScratchBytes != 64<<20 {
		t.Fatalf("set: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_MAX_INTERACTIVE": " 1 "}))
	if err != nil || w.MaxInteractive != 1 {
		t.Fatalf("lower bound: %+v %v", w, err)
	}
	for _, c := range []struct{ k, v string }{
		{"MEDIAVAULT_MEDIA_MAX_INTERACTIVE", "0"},
		{"MEDIAVAULT_MEDIA_MAX_INTERACTIVE", "-2"},
		{"MEDIAVAULT_MEDIA_MAX_INTERACTIVE", "65"},
		{"MEDIAVAULT_MEDIA_MAX_INTERACTIVE", "four"},
		{"MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES", "67108863"},
		{"MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES", "16G"},
		{"MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES", "-1"},
	} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", c.k: c.v}))
		if !hasVar(err, c.k) {
			t.Errorf("%s=%q: error %v does not name the variable", c.k, c.v, err)
		}
		if w.MaxInteractive != 0 || w.HLSTotalScratchBytes != 0 {
			t.Errorf("%s=%q: rejected value kept: %+v", c.k, c.v, w)
		}
	}
}

func TestLoadWorkerTranscoding(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.MaxTranscodes != 0 || w.X264Preset != "" {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	for _, p := range X264Presets {
		w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
			"MEDIAVAULT_MEDIA_MAX_TRANSCODES": " 64 ", "MEDIAVAULT_MEDIA_X264_PRESET": p}))
		if err != nil || w.MaxTranscodes != 64 || w.X264Preset != p {
			t.Fatalf("set %s: %+v %v", p, w, err)
		}
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_MAX_TRANSCODES": "1"}))
	if err != nil || w.MaxTranscodes != 1 {
		t.Fatalf("lower bound: %+v %v", w, err)
	}
	for _, c := range []struct{ k, v string }{
		{"MEDIAVAULT_MEDIA_MAX_TRANSCODES", "0"},
		{"MEDIAVAULT_MEDIA_MAX_TRANSCODES", "-1"},
		{"MEDIAVAULT_MEDIA_MAX_TRANSCODES", "65"},
		{"MEDIAVAULT_MEDIA_MAX_TRANSCODES", "two"},
		{"MEDIAVAULT_MEDIA_X264_PRESET", "placebo"},
		{"MEDIAVAULT_MEDIA_X264_PRESET", "VeryFast"},
		{"MEDIAVAULT_MEDIA_X264_PRESET", "veryfast --crf 0"},
	} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", c.k: c.v}))
		if !hasVar(err, c.k) {
			t.Errorf("%s=%q: error %v does not name the variable", c.k, c.v, err)
		}
		if w.MaxTranscodes != 0 || w.X264Preset != "" {
			t.Errorf("%s=%q: rejected value kept: %+v", c.k, c.v, w)
		}
	}
}

func TestLoadWorkerGPU(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.HWAccel != "auto" || w.MaxGPUTranscodes != 0 || w.NVENCPreset != "" || w.GPUEnv != nil {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	for _, m := range HWAccelModes {
		for _, p := range NVENCPresets {
			w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
				"MEDIAVAULT_MEDIA_HWACCEL": m, "MEDIAVAULT_MEDIA_NVENC_PRESET": " " + p, "MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES": "16"}))
			if err != nil || w.HWAccel != m || w.NVENCPreset != p || w.MaxGPUTranscodes != 16 {
				t.Fatalf("set %s %s: %+v %v", m, p, w, err)
			}
		}
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES": "1"}))
	if err != nil || w.MaxGPUTranscodes != 1 {
		t.Fatalf("lower bound: %+v %v", w, err)
	}
	for _, c := range []struct{ k, v string }{
		{"MEDIAVAULT_MEDIA_HWACCEL", "cuda"},
		{"MEDIAVAULT_MEDIA_HWACCEL", "NVIDIA"},
		{"MEDIAVAULT_MEDIA_HWACCEL", "auto,nvidia"},
		{"MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES", "0"},
		{"MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES", "17"},
		{"MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES", "-1"},
		{"MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES", "three"},
		{"MEDIAVAULT_MEDIA_NVENC_PRESET", "p0"},
		{"MEDIAVAULT_MEDIA_NVENC_PRESET", "p8"},
		{"MEDIAVAULT_MEDIA_NVENC_PRESET", "slow"},
		{"MEDIAVAULT_MEDIA_NVENC_PRESET", "P4"},
		{"MEDIAVAULT_MEDIA_NVENC_PRESET", "p4 -rc constqp"},
		{"MEDIAVAULT_MEDIA_HWACCEL", "intel"},
		{"MEDIAVAULT_MEDIA_HWACCEL", "qsv"},
		{"MEDIAVAULT_MEDIA_HWACCEL", "VAAPI"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "/dev/dri/card0"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "/dev/sda"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "renderD128"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "/dev/dri/renderD128/../../sda"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "/dev/dri/renderD128 -vf x"},
		{"MEDIAVAULT_MEDIA_VAAPI_DEVICE", "/dev/dri/renderD12345"},
	} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", c.k: c.v}))
		if !hasVar(err, c.k) {
			t.Errorf("%s=%q: error %v does not name the variable", c.k, c.v, err)
		}
		if w.HWAccel != "auto" || w.MaxGPUTranscodes != 0 || w.NVENCPreset != "" || w.VAAPIDevice != "" {
			t.Errorf("%s=%q: rejected value kept: %+v", c.k, c.v, w)
		}
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_HWACCEL": "vaapi",
		"MEDIAVAULT_MEDIA_VAAPI_DEVICE": " /dev/dri/renderD129"}))
	if err != nil || w.HWAccel != "vaapi" || w.VAAPIDevice != "/dev/dri/renderD129" {
		t.Errorf("VA-API device: %+v %v", w, err)
	}
	// The GPU children's environment comes from the worker's own, as set.
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
		"CUDA_VISIBLE_DEVICES": "1", "LD_LIBRARY_PATH": "/usr/local/nvidia/lib64", "LD_PRELOAD": "/x.so"}))
	if err != nil || len(w.GPUEnv) != 2 || w.GPUEnv[0] != "CUDA_VISIBLE_DEVICES=1" || w.GPUEnv[1] != "LD_LIBRARY_PATH=/usr/local/nvidia/lib64" {
		t.Errorf("GPU env %q %v", w.GPUEnv, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
		"LIBVA_DRIVER_NAME": "iHD", "LIBVA_DRIVERS_PATH": "/usr/lib/dri", "LIBVA_MESSAGING_LEVEL": "2"}))
	if err != nil || len(w.GPUEnv) != 2 || w.GPUEnv[0] != "LIBVA_DRIVER_NAME=iHD" || w.GPUEnv[1] != "LIBVA_DRIVERS_PATH=/usr/lib/dri" {
		t.Errorf("VA-API env %q %v", w.GPUEnv, err)
	}
}

// TestWorkerGPUEnvEmptyIsSet: an operator's empty CUDA_VISIBLE_DEVICES
// ("hide every GPU") reaches the GPU children as empty; an unset one is
// not passed at all.
func TestWorkerGPUEnvEmptyIsSet(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "CUDA_VISIBLE_DEVICES": ""}))
	if err != nil || len(w.GPUEnv) != 1 || w.GPUEnv[0] != "CUDA_VISIBLE_DEVICES=" {
		t.Errorf("empty CUDA_VISIBLE_DEVICES: GPU env %q %v", w.GPUEnv, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || len(w.GPUEnv) != 0 {
		t.Errorf("unset: GPU env %q %v", w.GPUEnv, err)
	}
}

func TestLoadWorkerDownloadEncodes(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.MaxDownloadEncodes != 0 || w.DownloadX265Preset != "" || w.DownloadCRFHigh != 0 ||
		w.DownloadMaxRateLow != 0 || w.DownloadCacheBytes != 0 {
		t.Fatalf("defaults: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x",
		"MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES": "16", "MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET": " slow ",
		"MEDIAVAULT_MEDIA_DOWNLOAD_CRF_HIGH": "1", "MEDIAVAULT_MEDIA_DOWNLOAD_CRF_MEDIUM": "51", "MEDIAVAULT_MEDIA_DOWNLOAD_CRF_LOW": "22",
		"MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_HIGH": "240000000", "MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_MEDIUM": "1000000",
		"MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_LOW": "4000000", "MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES": "67108864"}))
	if err != nil || w.MaxDownloadEncodes != 16 || w.DownloadX265Preset != "slow" || w.DownloadCRFHigh != 1 ||
		w.DownloadCRFMedium != 51 || w.DownloadCRFLow != 22 || w.DownloadMaxRateHigh != 240_000_000 ||
		w.DownloadMaxRateMedium != 1_000_000 || w.DownloadMaxRateLow != 4_000_000 || w.DownloadCacheBytes != 64<<20 {
		t.Fatalf("set: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES": "0"}))
	if err != nil || w.DownloadCacheBytes != 0 {
		t.Fatalf("cache off: %+v %v", w, err)
	}
	for _, c := range []struct{ k, v string }{
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES", "0"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES", "17"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES", "one"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET", "placebo"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET", "Medium"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET", "medium:crf=0"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CRF_HIGH", "0"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CRF_MEDIUM", "52"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CRF_LOW", "19.5"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_HIGH", "999999"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_MEDIUM", "240000001"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_LOW", "5M"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", "-1"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", "1024"},
		{"MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", "10G"},
	} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", c.k: c.v}))
		if !hasVar(err, c.k) {
			t.Errorf("%s=%q: error %v does not name the variable", c.k, c.v, err)
		}
		if w.MaxDownloadEncodes != 0 || w.DownloadX265Preset != "" || w.DownloadCRFHigh+w.DownloadCRFMedium+w.DownloadCRFLow != 0 ||
			w.DownloadMaxRateHigh+w.DownloadMaxRateMedium+w.DownloadMaxRateLow != 0 || w.DownloadCacheBytes != 0 {
			t.Errorf("%s=%q: rejected value kept: %+v", c.k, c.v, w)
		}
	}
}

func TestLoadWorkerScratchOnDisk(t *testing.T) {
	for v, want := range map[string]bool{"": false, "allow": true} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK": v}))
		if err != nil || w.ScratchOnDisk != want {
			t.Errorf("%q: ScratchOnDisk %v, %v; want %v", v, w.ScratchOnDisk, err, want)
		}
	}
	for _, v := range []string{"yes", "1", "true", "Allow"} {
		_, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK": v}))
		if !hasVar(err, "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK") {
			t.Errorf("%q: error %v does not name the variable", v, err)
		}
	}
}
