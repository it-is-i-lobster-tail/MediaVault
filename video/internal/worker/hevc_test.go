package worker

import (
	"context"
	"io"
	"net/http"
	"testing"
)

func TestPickHEVCLevel(t *testing.T) {
	for _, c := range []struct {
		w, h    int
		fps     float64
		maxRate int
		want    string
	}{
		// The defaults of the three levels, at film and at 60 fps.
		{3840, 2160, 24, 25_000_000, "5.1"},
		{3840, 2160, 60, 25_000_000, "5.1"},
		{1920, 1080, 24, 10_000_000, "4.1"},
		{1920, 1080, 60, 10_000_000, "4.1"},
		{1280, 720, 24, 5_000_000, "3.1"},
		{1280, 720, 60, 5_000_000, "4.0"},
		// The picture alone.
		{640, 360, 24, 1_000_000, "3.0"},
		{1024, 576, 30, 1_000_000, "3.1"},
		// A 4K ceiling over 26.6 Mb/s needs 5.2's buffer.
		{3840, 2160, 24, 30_000_000, "5.2"},
		// 4K at 120 fps is 5.2 by sample rate.
		{3840, 2160, 120, 25_000_000, "5.2"},
		// Unknown frame rate counts as 60.
		{1280, 720, 0, 5_000_000, "4.0"},
		// Past every level: the highest.
		{8192, 4320, 120, 240_000_000, "6.2"},
	} {
		got := HEVCLevelName(PickHEVCLevel(c.w, c.h, c.fps, c.maxRate, EncodeBufSize(c.maxRate)))
		if got != c.want {
			t.Errorf("%dx%d@%v %d b/s: level %s, want %s", c.w, c.h, c.fps, c.maxRate, got, c.want)
		}
	}
	// Each dimension is bounded by sqrt(8 * MaxLumaPs): a 4096x136 strip
	// fits 3.0's picture size but not its width.
	if got := HEVCLevelName(PickHEVCLevel(4096, 136, 24, 1_000_000, EncodeBufSize(1_000_000))); got == "3.0" {
		t.Errorf("a 4096-wide strip got level 3.0")
	}
}

func TestHEVCCodecs(t *testing.T) {
	if got := HEVCCodecs(HEVCMain, 93); got != "hvc1.1.6.L93.90" {
		t.Errorf("main: %s", got)
	}
	if got := HEVCCodecs(HEVCMain10, 153); got != "hvc1.2.4.L153.90" {
		t.Errorf("main10: %s", got)
	}
	for idc, name := range map[int]string{90: "3.0", 93: "3.1", 120: "4.0", 123: "4.1", 153: "5.1", 186: "6.2"} {
		if HEVCLevelName(idc) != name {
			t.Errorf("level %d named %s", idc, HEVCLevelName(idc))
		}
	}
	if EncodeBufSize(25_000_000) != 37_500_000 {
		t.Errorf("buffer %d", EncodeBufSize(25_000_000))
	}
}

func TestHLSStatusClient(t *testing.T) {
	answer := ""
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != PathHLSJobs+"/"+testID {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		io.WriteString(w, answer)
	})
	ctx := context.Background()
	answer = `{"id":"` + testID + `","segments":10,"stored":[0,1,5]}`
	st, err := cl.HLSStatus(ctx, testID)
	if err != nil || st.Segments != 10 || len(st.Stored) != 3 {
		t.Fatalf("status %+v %v", st, err)
	}
	for _, bad := range []string{
		`{"id":"00000000-0000-4000-8000-000000000000","segments":10,"stored":[]}`,
		`{"id":"` + testID + `","segments":10,"stored":[1,1]}`,
		`{"id":"` + testID + `","segments":10,"stored":[10]}`,
		`{"id":"` + testID + `","segments":10,"stored":[-1]}`,
		`{"id":"` + testID + `","segments":-1}`,
	} {
		answer = bad
		if _, err := cl.HLSStatus(ctx, testID); !IsProtocolError(err) {
			t.Errorf("%s: %v, want a protocol error", bad, err)
		}
	}
	if _, err := cl.HLSStatus(ctx, "../x"); err == nil {
		t.Error("a bad id reached the URL")
	}
}
