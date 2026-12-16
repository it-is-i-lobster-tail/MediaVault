// Package transcodetest provides a fake audiotranscode.Runner for tests: sources
// are small files whose first line is a JSON audiotranscode.SourceInfo, and
// outputs are deterministic bytes.
package transcodetest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
)

// Fake records calls and can block, fail or stream on demand.
type Fake struct {
	mu      sync.Mutex
	calls   []string
	errs    []error
	Started chan string   // receives "digest[:8]/profile" when an encode starts (if non-nil)
	Gate    chan struct{} // encodes wait for a value (or close) when non-nil
	// LiveFn replaces the default live output: a header line, then Chunks
	// chunks of 64 KiB (default 2; negative streams until the context ends).
	LiveFn func(ctx context.Context, req audiotranscode.EncodeRequest, out io.Writer) error
	Chunks int
	Size   int // output bytes per encode (default 4096)
}

// Source returns a fake source file body.
func Source(info audiotranscode.SourceInfo) []byte {
	b, _ := json.Marshal(info)
	return append(append(b, '\n'), []byte(strings.Repeat("audio-payload ", 64))...)
}

// FailNext queues errors returned by the next encodes.
func (f *Fake) FailNext(e ...error) {
	f.mu.Lock()
	f.errs = append(f.errs, e...)
	f.mu.Unlock()
}

// Calls lists started encodes in order.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...)
}

func (f *Fake) Version() string { return "fake 1" }

func (f *Fake) Probe(ctx context.Context, src *os.File) (audiotranscode.SourceInfo, error) {
	line, e := bufio.NewReader(io.LimitReader(src, 4096)).ReadString('\n')
	if e != nil {
		return audiotranscode.SourceInfo{}, audiotranscode.ErrUnsupported
	}
	var s audiotranscode.SourceInfo
	if e = json.Unmarshal([]byte(line), &s); e != nil {
		return audiotranscode.SourceInfo{}, audiotranscode.ErrUnsupported
	}
	return s, nil
}

func name(req audiotranscode.EncodeRequest) string {
	return req.Info.Digest[:8] + "/" + req.Rep.Profile
}

func (f *Fake) Encode(ctx context.Context, req audiotranscode.EncodeRequest) error {
	f.mu.Lock()
	f.calls = append(f.calls, name(req))
	f.mu.Unlock()
	if f.Started != nil {
		select {
		case f.Started <- name(req):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.Gate != nil {
		select {
		case <-f.Gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	var e error
	if len(f.errs) > 0 {
		e, f.errs = f.errs[0], f.errs[1:]
	}
	f.mu.Unlock()
	if e != nil {
		return e
	}
	size := f.Size
	if size == 0 {
		size = 4096
	}
	out := audiotranscode.OutputInfo{Container: req.Rep.Encoder.ProbeContainer(), Codec: req.Rep.Encoder.Codec, Channels: req.Rep.Channels, DurationMS: req.Info.DurationMS,
		Chapters: make([]int64, req.Info.Chapters), MoovFirst: req.Rep.Encoder.Faststart}
	head, _ := json.Marshal(out)
	body := append(head, '\n')
	fill := fmt.Sprintf("%s|%s|%s;", req.Info.Digest, req.Rep.Profile, req.Rep.Encoder.ID)
	for len(body) < size {
		body = append(body, fill...)
	}
	return os.WriteFile(req.Out, body[:max(size, len(head)+1)], 0600)
}

func (f *Fake) Live(ctx context.Context, req audiotranscode.EncodeRequest, out io.Writer) error {
	if f.LiveFn != nil {
		return f.LiveFn(ctx, req, out)
	}
	if _, e := fmt.Fprintf(out, "LIVE %s start=%d\n", req.Rep.Profile, req.StartMS); e != nil {
		return e
	}
	chunk := make([]byte, 64<<10)
	n := f.Chunks
	if n == 0 {
		n = 2
	}
	for i := 0; n < 0 || i < n; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, e := out.Write(chunk); e != nil {
			return e
		}
		if n < 0 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return nil
}

func (f *Fake) Check(ctx context.Context, path string) (audiotranscode.OutputInfo, error) {
	fh, e := os.Open(path)
	if e != nil {
		return audiotranscode.OutputInfo{}, e
	}
	defer fh.Close()
	line, e := bufio.NewReader(fh).ReadString('\n')
	if e != nil {
		return audiotranscode.OutputInfo{}, errors.New("bad output")
	}
	var o audiotranscode.OutputInfo
	if e = json.Unmarshal([]byte(line), &o); e != nil {
		return audiotranscode.OutputInfo{}, errors.New("bad output")
	}
	return o, nil
}
