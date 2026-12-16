package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSubtitlesClient(t *testing.T) {
	var sent atomic.Value
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent.Store(r.Method + " " + r.URL.Path + " " + strings.TrimSpace(string(b)))
		io.WriteString(w, `{"subtitles":[{"stream":4,"vtt":"WEBVTT\n"},{"stream":2,"vtt":"WEBVTT\n\n00:01.000 --> 00:02.000\nhi\n"}]}`)
	})
	res, err := cl.Subtitles(context.Background(), SubtitlesRequest{Root: "a", Path: "b.mkv", Streams: []int{4, 2}})
	if err != nil || len(res.Subtitles) != 2 || res.Subtitles[1].Stream != 2 || !strings.Contains(res.Subtitles[1].VTT, "hi") {
		t.Fatalf("subtitles: %+v %v", res, err)
	}
	if want := `POST /v1/subtitles {"root":"a","path":"b.mkv","streams":[4,2]}`; sent.Load() != want {
		t.Errorf("sent %q\nwant %q", sent.Load(), want)
	}
}

func TestSubtitlesClientRefusesBadInput(t *testing.T) {
	var calls atomic.Int32
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	for _, n := range []int{0, MaxSubtitleStreams + 1} {
		if _, err := cl.Subtitles(context.Background(), SubtitlesRequest{Streams: make([]int, n)}); err == nil {
			t.Errorf("%d streams accepted", n)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d requests reached the server", n)
	}
}

// TestSubtitlesClientChecksTheAnswer: an answer that does not match the
// request, or is not WebVTT, is the worker breaking the protocol; one over
// the caps is too large.
func TestSubtitlesClientChecksTheAnswer(t *testing.T) {
	ctx := context.Background()
	req := SubtitlesRequest{Root: "a", Path: "b", Streams: []int{1, 2}}
	answer := func(tracks ...SubtitleTrack) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(SubtitlesResult{Subtitles: tracks})
		}
	}
	vtt := "WEBVTT\n"
	for name, h := range map[string]http.HandlerFunc{
		"too few":     answer(SubtitleTrack{1, vtt}),
		"too many":    answer(SubtitleTrack{1, vtt}, SubtitleTrack{2, vtt}, SubtitleTrack{3, vtt}),
		"wrong order": answer(SubtitleTrack{2, vtt}, SubtitleTrack{1, vtt}),
		"not webvtt":  answer(SubtitleTrack{1, vtt}, SubtitleTrack{2, "1\n00:00:01,000 --> 00:00:02,000\nx\n"}),
	} {
		_, err := srv(t, h).Subtitles(ctx, req)
		if !IsProtocolError(err) {
			t.Errorf("%s: %v, want a protocol error", name, err)
		}
	}
	tooLarge := func(what string, err error) {
		t.Helper()
		var we *Error
		if !errors.As(err, &we) || we.Code != CodeTooLarge {
			t.Errorf("%s: %v, want too_large", what, err)
		}
	}
	big := "WEBVTT\n\n" + strings.Repeat("x", MaxSubtitleBytes)
	_, err := srv(t, answer(SubtitleTrack{1, vtt}, SubtitleTrack{2, big})).Subtitles(ctx, req)
	tooLarge("one track over the cap", err)
	half := "WEBVTT\n\n" + strings.Repeat("x", MaxSubtitleBytes-16)
	n := MaxSubtitlesBytes/len(half) + 1
	many := SubtitlesRequest{Streams: make([]int, n)}
	tracks := make([]SubtitleTrack, n)
	for i := range tracks {
		many.Streams[i] = i
		tracks[i] = SubtitleTrack{i, half}
	}
	_, err = srv(t, answer(tracks...)).Subtitles(ctx, many)
	tooLarge(fmt.Sprintf("%d tracks over the total cap", n), err)
}

// TestHLSJobGroupJSON: the group is optional and omitted when empty.
func TestHLSJobGroupJSON(t *testing.T) {
	r := HLSJobRequest{Root: "a", Path: "b", Kind: HLSKindVideo, SegmentStartsMS: []int64{0}}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "group") {
		t.Errorf("empty group encoded: %s", b)
	}
	r.Group = testID
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), `"group":"`+testID+`"`) {
		t.Errorf("group not encoded: %s", b)
	}
	k, _ := json.Marshal(KeyframesRequest{Root: "a", Path: "b", Priority: PriorityInteractive})
	if want := `{"root":"a","path":"b","stream":0,"priority":"interactive"}`; string(k) != want {
		t.Errorf("keyframes request %s, want %s", k, want)
	}
}
