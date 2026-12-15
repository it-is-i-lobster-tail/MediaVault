package ctl

import (
	"net/http"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// TestUnsupportedAnswer: only 422 playback_unsupported means the session's
// GPU has gone; busy, preparing and other refusals do not start a new
// session.
func TestUnsupportedAnswer(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   bool
	}{
		{422, `{"code":"playback_unsupported","title":"Unprocessable Entity","status":422}`, true},
		{422, `{"code":"invalid_request"}`, false},
		{422, `not json`, false},
		{503, `{"code":"worker_unavailable"}`, false},
		{503, `{"code":"preparing"}`, false},
		{200, `init`, false},
	} {
		if got := unsupportedAnswer(&http.Response{StatusCode: c.status}, []byte(c.body)); got != c.want {
			t.Errorf("%d %s: %v", c.status, c.body, got)
		}
	}
}

// TestNVENCGoneSkipsOtherSessions: a software, copy or direct session is
// never fetched to look for a gone GPU.
func TestNVENCGoneSkipsOtherSessions(t *testing.T) {
	sw, nv := apigen.Software, apigen.Nvenc
	for _, ps := range []*apigen.PlaySession{
		{Mode: apigen.PlaybackModeHls, Video: apigen.PlaybackVideo{Encoder: &sw}},
		{Mode: apigen.PlaybackModeHls},
		{Mode: apigen.PlaybackModeDirect, Video: apigen.PlaybackVideo{Encoder: &nv}},
	} {
		// A nil context and URL would fail any fetch: none is made.
		if gone, err := gpuGone(nil, "", ps); gone || err != nil {
			t.Errorf("%+v: gone %v, err %v", ps.Video, gone, err)
		}
	}
}
