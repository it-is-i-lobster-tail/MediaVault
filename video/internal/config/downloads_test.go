package config

import (
	"slices"
	"testing"
	"time"
)

func TestLoadDownloads(t *testing.T) {
	base := map[string]string{"CUEMARKD_DATA_DIR": t.TempDir()}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := LoadServer(envOf(base))
	if err != nil {
		t.Fatal(err)
	}
	d := c.Downloads
	if !d.Enabled || !d.LossyHDR || !slices.Equal(d.Levels, DownloadLevels) || d.MaxPerDevice != 200 || d.Lifetime != 720*time.Hour {
		t.Fatalf("defaults: %+v", d)
	}
	c, err = LoadServer(envOf(with("CUEMARKD_DOWNLOADS", "false", "CUEMARKD_DOWNLOADS_LEVELS", "low, highest",
		"CUEMARKD_DOWNLOADS_LOSSY_HDR", "0", "CUEMARKD_DOWNLOADS_MAX_PER_DEVICE", "5", "CUEMARKD_DOWNLOADS_LIFETIME", "48h")))
	if err != nil {
		t.Fatal(err)
	}
	d = c.Downloads
	// Levels come back in the API's order, whatever order they were given.
	if d.Enabled || d.LossyHDR || !slices.Equal(d.Levels, []string{"highest", "low"}) || d.MaxPerDevice != 5 || d.Lifetime != 48*time.Hour {
		t.Fatalf("set: %+v", d)
	}
	if s := d.String(); s != "enabled=false levels=highest,low lossy_hdr=false max_per_device=5 lifetime=48h0m0s" {
		t.Errorf("String: %s", s)
	}
	for _, kv := range [][2]string{
		{"CUEMARKD_DOWNLOADS", "maybe"},
		{"CUEMARKD_DOWNLOADS_LOSSY_HDR", "yes please"},
		{"CUEMARKD_DOWNLOADS_LEVELS", "ultra"},
		{"CUEMARKD_DOWNLOADS_LEVELS", "high,high"},
		{"CUEMARKD_DOWNLOADS_LEVELS", "high,"},
		{"CUEMARKD_DOWNLOADS_MAX_PER_DEVICE", "0"},
		{"CUEMARKD_DOWNLOADS_MAX_PER_DEVICE", "10001"},
		{"CUEMARKD_DOWNLOADS_MAX_PER_DEVICE", "lots"},
		{"CUEMARKD_DOWNLOADS_LIFETIME", "30d"},
		{"CUEMARKD_DOWNLOADS_LIFETIME", "59m"},
		{"CUEMARKD_DOWNLOADS_LIFETIME", "8761h"},
	} {
		_, err := LoadServer(envOf(with(kv[0], kv[1])))
		if !hasVar(err, kv[0]) {
			t.Errorf("%s=%q: error %v does not name the variable", kv[0], kv[1], err)
		}
	}
}

func TestLoadWorkerDownloadJobs(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"CUEMARKD_MEDIA_ROOTS": "a=/x"}))
	if err != nil || w.MaxDownloadJobs != 0 {
		t.Fatalf("default: %+v %v", w, err)
	}
	w, err = LoadWorker(lookupOf(map[string]string{"CUEMARKD_MEDIA_ROOTS": "a=/x", "CUEMARKD_MEDIA_DOWNLOAD_MAX_JOBS": "2"}))
	if err != nil || w.MaxDownloadJobs != 2 {
		t.Fatalf("set: %+v %v", w, err)
	}
	for _, v := range []string{"0", "-1", "1025", "two"} {
		_, err := LoadWorker(lookupOf(map[string]string{"CUEMARKD_MEDIA_ROOTS": "a=/x", "CUEMARKD_MEDIA_DOWNLOAD_MAX_JOBS": v}))
		if !hasVar(err, "CUEMARKD_MEDIA_DOWNLOAD_MAX_JOBS") {
			t.Errorf("%q: %v", v, err)
		}
	}
}
