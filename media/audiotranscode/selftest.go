package audiotranscode

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// selfTest encodes half a second of silence with the configured lossy row
// (profile 96) and lossless row (from PCM) and verifies each output with
// Check. A build that lists a muxer but refuses the codec in it (FFmpeg 9.1
// refuses Opus in CAF) fails here at startup, leaving the service
// original-only with the reason in EncErr, instead of failing every encode.
func selfTest(ctx context.Context, run Runner, enc, lossless *Encoder) error {
	dir, e := os.MkdirTemp("", "mediavault-transcode-selftest-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(dir)
	const rate, channels, ms = 48000, 2, 500
	n := rate * channels * 2 * ms / 1000
	wav := make([]byte, 44+n)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+n))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], channels)
	binary.LittleEndian.PutUint32(wav[24:], rate)
	binary.LittleEndian.PutUint32(wav[28:], rate*channels*2)
	binary.LittleEndian.PutUint16(wav[32:], channels*2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(n))
	srcPath := filepath.Join(dir, "in.wav")
	if e := os.WriteFile(srcPath, wav, 0600); e != nil {
		return e
	}
	info := SourceInfo{Container: "wav", Codec: "pcm_s16le", SampleRate: rate, Channels: channels, Bits: 16, DurationMS: ms, Size: int64(len(wav))}
	for _, r := range Plan(info, Music, enc, lossless) {
		if r.Passthrough || (r.Profile != FLAC && r.Profile != "96") {
			continue
		}
		src, e := os.Open(srcPath)
		if e != nil {
			return e
		}
		out := filepath.Join(dir, r.Profile+"."+r.Encoder.Ext)
		e = run.Encode(ctx, EncodeRequest{Src: src, Info: info, Rep: r, Out: out, Timeout: 20 * time.Second, MaxBytes: 16 << 20})
		src.Close()
		if e != nil {
			return fmt.Errorf("%s self-test encode: %w", r.Encoder.ID, e)
		}
		got, e := run.Check(ctx, out)
		if e != nil {
			return fmt.Errorf("%s self-test output: %w", r.Encoder.ID, e)
		}
		if got.Codec != r.Encoder.Codec {
			return fmt.Errorf("%s self-test output has codec %q", r.Encoder.ID, got.Codec)
		}
	}
	return nil
}
