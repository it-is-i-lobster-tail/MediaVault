package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// env is what the generator learned about the local ffmpeg.
type env struct {
	ffmpeg   string
	ffprobe  string
	version  string
	encoders map[string]bool
	filters  map[string]bool
	font     string // a usable TTF for drawtext, or ""
}

var fontCandidates = []string{
	"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
	"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
	"/usr/share/fonts/TTF/DejaVuSans.ttf",
	"/System/Library/Fonts/Supplemental/Arial.ttf",
	"/Library/Fonts/Arial.ttf",
}

// discover probes ffmpeg once: version, encoders and filters.
func discover(ctx context.Context, ffmpeg, ffprobe string) (*env, error) {
	e := &env{ffmpeg: ffmpeg, ffprobe: ffprobe, encoders: map[string]bool{}, filters: map[string]bool{}}
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-version").Output()
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", ffmpeg, err)
	}
	e.version, _, _ = strings.Cut(string(out), "\n")
	e.encoders, err = listNames(ctx, ffmpeg, "-encoders")
	if err != nil {
		return nil, err
	}
	e.filters, err = listNames(ctx, ffmpeg, "-filters")
	if err != nil {
		return nil, err
	}
	if e.filters["drawtext"] {
		for _, f := range fontCandidates {
			if _, err := os.Stat(f); err == nil {
				e.font = f
				break
			}
		}
	}
	return e, nil
}

// listNames parses the second column of `ffmpeg -encoders` / `-filters`.
func listNames(ctx context.Context, ffmpeg, what string) (map[string]bool, error) {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", what).Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg %s: %w", what, err)
	}
	names := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	started := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "---") {
			started = true
			continue
		}
		if !started {
			continue
		}
		if f := strings.Fields(line); len(f) >= 2 {
			names[f[1]] = true
		}
	}
	return names, sc.Err()
}

// pick returns the first available encoder of the list.
func (e *env) pick(encoders []string) (string, bool) {
	for _, n := range encoders {
		if e.encoders[n] {
			return n, true
		}
	}
	return "", false
}

// ffmpegRun runs ffmpeg quietly and returns the tail of stderr on failure.
func (e *env) ffmpegRun(ctx context.Context, args ...string) error {
	full := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, args...)
	cmd := exec.CommandContext(ctx, e.ffmpeg, full...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, tail(stderr.String(), 3))
	}
	return nil
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
