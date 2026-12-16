package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const testID = "0b4fd1a8-3c47-4c55-9a5e-0d3c1d7e2f60"

func TestHLSClientRequestShape(t *testing.T) {
	var got atomic.Value
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(r.Method + " " + r.URL.Path + " " + strings.TrimSpace(string(b)))
		switch {
		case r.Method == "PUT":
			io.WriteString(w, `{"id":"`+testID+`","segments":2}`)
		case strings.HasSuffix(r.URL.Path, "/init.mp4"):
			w.Write([]byte("init"))
		case strings.Contains(r.URL.Path, "/segments/"):
			w.Header().Set("Content-Length", "3")
			w.Write([]byte("seg"))
		case r.Method == "DELETE":
			w.WriteHeader(204)
		case r.URL.Path == PathKeyframes:
			io.WriteString(w, `{"times_ms":[0,2000],"duration_ms":4000}`)
		case r.URL.Path == PathSubtitle:
			io.WriteString(w, `{"vtt":"WEBVTT\n"}`)
		}
	})
	ctx := context.Background()
	info, err := cl.HLSCreate(ctx, testID, HLSJobRequest{Root: "a", Path: "b", Kind: HLSKindVideo, SegmentStartsMS: []int64{0, 6000}})
	if err != nil || info.Segments != 2 {
		t.Fatalf("create: %+v %v", info, err)
	}
	if want := `PUT /v1/hls/jobs/` + testID + ` {"root":"a","path":"b","kind":"video","stream":0,"segment_starts_ms":[0,6000]}`; got.Load() != want {
		t.Errorf("create sent %q\nwant %q", got.Load(), want)
	}
	if b, err := cl.HLSInit(ctx, testID); err != nil || string(b) != "init" {
		t.Errorf("init: %q %v", b, err)
	}
	body, size, err := cl.HLSSegment(ctx, testID, 7)
	if err != nil || size != 3 {
		t.Fatalf("segment: %d %v", size, err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if string(b) != "seg" || got.Load() != "GET /v1/hls/jobs/"+testID+"/segments/7 " {
		t.Errorf("segment: %q via %q", b, got.Load())
	}
	if err := cl.HLSDelete(ctx, testID); err != nil || got.Load() != "DELETE /v1/hls/jobs/"+testID+" " {
		t.Errorf("delete: %v via %q", err, got.Load())
	}
	if kf, err := cl.Keyframes(ctx, KeyframesRequest{Root: "a", Path: "b"}); err != nil || len(kf.TimesMS) != 2 || kf.DurationMS != 4000 {
		t.Errorf("keyframes: %+v %v", kf, err)
	}
	if st, err := cl.Subtitle(ctx, SubtitleRequest{Root: "a", Path: "b.srt"}); err != nil || st.VTT != "WEBVTT\n" {
		t.Errorf("subtitle: %+v %v", st, err)
	}
}

// TestHLSClientRefusesBadInput: the client checks ids and numbers before
// they reach a URL.
func TestHLSClientRefusesBadInput(t *testing.T) {
	var calls atomic.Int32
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	ctx := context.Background()
	for _, id := range []string{"", "x", "../../v1/probe", testID + "/../x", testID[:35] + "/", strings.Replace(testID, "-", "_", 1), testID + "0", "0b4fd1a8-3c47-4c55-9a5e-0d3c1d7e2fg0"} {
		if _, err := cl.HLSCreate(ctx, id, HLSJobRequest{}); err == nil {
			t.Errorf("create %q accepted", id)
		}
		if _, err := cl.HLSInit(ctx, id); err == nil {
			t.Errorf("init %q accepted", id)
		}
		if _, _, err := cl.HLSSegment(ctx, id, 0); err == nil {
			t.Errorf("segment %q accepted", id)
		}
		if err := cl.HLSDelete(ctx, id); err == nil {
			t.Errorf("delete %q accepted", id)
		}
	}
	for _, n := range []int{-1, MaxHLSSegments} {
		if _, _, err := cl.HLSSegment(ctx, testID, n); err == nil {
			t.Errorf("segment %d accepted", n)
		}
	}
	if _, err := cl.HLSCreate(ctx, testID, HLSJobRequest{SegmentStartsMS: make([]int64, MaxHLSSegments+1)}); err == nil {
		t.Error("oversized plan accepted")
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d requests reached the server", n)
	}
	if !ValidJobID(strings.ToUpper(testID)) {
		t.Error("upper-case UUID refused")
	}
}

func TestHLSClientLimits(t *testing.T) {
	ctx := context.Background()
	big := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(n))
			w.Write(make([]byte, min(n, 1<<20)))
		}
	}
	tooLarge := func(what string, err error) {
		t.Helper()
		var we *Error
		if !errors.As(err, &we) || we.Code != CodeTooLarge {
			t.Errorf("%s: %v, want too_large", what, err)
		}
	}
	_, err := srv(t, big(MaxHLSInitBytes+1)).HLSInit(ctx, testID)
	tooLarge("init by length", err)
	_, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // chunked: no Content-Length
		w.Write(make([]byte, MaxHLSInitBytes+1))
	}).HLSInit(ctx, testID)
	tooLarge("init chunked", err)
	_, _, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(MaxHLSSegmentBytes+1, 10))
		w.WriteHeader(200)
	}).HLSSegment(ctx, testID, 0)
	tooLarge("segment", err)
	_, _, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		w.Write([]byte("abc"))
	}).HLSSegment(ctx, testID, 0)
	var we *Error
	if !errors.As(err, &we) || we.Code != CodeUnavailable {
		t.Errorf("segment without length: %v", err)
	}
	// A short body is an error to the reader, not a silent truncation.
	body, _, err := srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.Write([]byte("abc"))
	}).HLSSegment(ctx, testID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(body); err == nil {
		t.Error("short segment body read without error")
	}
	body.Close()

	many := make([]string, MaxKeyframes+1)
	for i := range many {
		many[i] = "1"
	}
	_, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"times_ms":[%s],"duration_ms":1}`, strings.Join(many, ","))
	}).Keyframes(ctx, KeyframesRequest{})
	tooLarge("keyframes", err)
	_, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"vtt":"%s"}`, strings.Repeat("x", MaxSubtitleBytes+1))
	}).Subtitle(ctx, SubtitleRequest{})
	tooLarge("subtitle", err)
	_, err = srv(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"vtt":"%s"}`, strings.Repeat("x", maxSubtitleResponse))
	}).Subtitle(ctx, SubtitleRequest{})
	if err == nil {
		t.Error("subtitle response over the cap accepted")
	}
}

func TestHLSClientErrors(t *testing.T) {
	ctx := context.Background()
	notFound := srv(t, func(w http.ResponseWriter, r *http.Request) { writeErr(w, 404, CodeJobNotFound, "no such job") })
	if err := notFound.HLSDelete(ctx, testID); err != nil {
		t.Errorf("delete of an unknown job: %v", err)
	}
	if _, err := notFound.HLSInit(ctx, testID); !IsJobNotFound(err) {
		t.Errorf("init: %v", err)
	}
	if _, _, err := notFound.HLSSegment(ctx, testID, 0); !IsJobNotFound(err) {
		t.Errorf("segment: %v", err)
	}
	conflict := srv(t, func(w http.ResponseWriter, r *http.Request) { writeErr(w, 409, CodeConflict, "different") })
	var we *Error
	if _, err := conflict.HLSCreate(ctx, testID, HLSJobRequest{}); !errors.As(err, &we) || we.Code != CodeConflict || IsJobNotFound(err) {
		t.Errorf("conflict: %v", err)
	}
	busy := srv(t, func(w http.ResponseWriter, r *http.Request) { writeErr(w, 503, CodeBusy, "full") })
	if _, err := busy.HLSCreate(ctx, testID, HLSJobRequest{}); !IsBusy(err) {
		t.Errorf("busy: %v", err)
	}
	if err := busy.HLSDelete(ctx, testID); !IsBusy(err) {
		t.Errorf("delete busy: %v", err)
	}
}
