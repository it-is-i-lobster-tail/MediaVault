// Command fixtures generates the fixture media library used by MediaVault's tests.
//
//	go run ./tools/fixtures -out <dir>
//
// Everything is synthesised with the system ffmpeg's own sources; nothing is
// downloaded and the output is never committed. The library layout is declared
// as data in specs.go; the same tables yield the files and <dir>/manifest.json.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "fixtures:", err)
		os.Exit(1)
	}
}

type options struct {
	out, only, ffmpeg, ffprobe string
	force, list, verify        bool
	jobs                       int
}

// globToRegexp converts a comma separated list of globs to one regexp. Unlike
// path.Match, * matches across slashes, so -only '*hevc*' works anywhere.
func globToRegexp(globs string) (*regexp.Regexp, error) {
	var alts []string
	for _, g := range strings.Split(globs, ",") {
		if g = strings.TrimSpace(g); g == "" {
			continue
		}
		var b strings.Builder
		for _, r := range g {
			switch r {
			case '*':
				b.WriteString(".*")
			case '?':
				b.WriteString(".")
			default:
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
		alts = append(alts, b.String())
	}
	if len(alts) == 0 {
		return nil, errors.New("empty -only glob")
	}
	return regexp.Compile("^(?:" + strings.Join(alts, "|") + ")$")
}

type status int

const (
	stGenerated status = iota
	stExists
	stSkipped
	stFailed
)

type result struct {
	st     status
	reason string
	took   time.Duration
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var o options
	fs := flag.NewFlagSet("fixtures", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.out, "out", "", "output directory (required unless -list)")
	fs.StringVar(&o.only, "only", "", "comma separated globs of output paths to generate; * matches across /")
	fs.BoolVar(&o.force, "force", false, "regenerate files that already exist")
	fs.BoolVar(&o.list, "list", false, "print what would be generated and exit")
	fs.BoolVar(&o.verify, "verify", false, "after generating, ffprobe every media file and compare it with the manifest")
	fs.IntVar(&o.jobs, "j", runtime.NumCPU(), "parallel ffmpeg processes")
	fs.StringVar(&o.ffmpeg, "ffmpeg", "ffmpeg", "ffmpeg binary")
	fs.StringVar(&o.ffprobe, "ffprobe", "ffprobe", "ffprobe binary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.out == "" && !o.list {
		return errors.New("-out is required")
	}
	if o.jobs < 1 {
		o.jobs = 1
	}

	p := buildPlan()
	var match *regexp.Regexp
	if o.only != "" {
		var err error
		if match, err = globToRegexp(o.only); err != nil {
			return err
		}
	}
	sel := selectJobs(p, match)
	if match != nil && len(sel) == 0 {
		return fmt.Errorf("-only %q matches nothing; try -list", o.only)
	}

	var e *env
	if ff, err := exec.LookPath(o.ffmpeg); err == nil {
		fp, _ := exec.LookPath(o.ffprobe)
		if e, err = discover(ctx, ff, fp); err != nil {
			return err
		}
	} else if !o.list {
		return fmt.Errorf("ffmpeg not found (%s): %w", o.ffmpeg, err)
	}

	if o.list {
		for _, j := range sel {
			note := ""
			if e != nil {
				if r := j.check(e); r != "" {
					note = "\tSKIP: " + r
				}
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s%s\n", j.kind, j.rel, j.desc, note)
		}
		fmt.Fprintf(stdout, "%d files\n", len(sel))
		return nil
	}

	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Join(o.out, workDir))
	start := time.Now()
	fmt.Fprintf(stdout, "%s; %d files, %d workers\n", e.version, len(sel), o.jobs)

	results := execute(ctx, e, o, sel, stdout)
	if err := ctx.Err(); err != nil {
		return err
	}

	m := assemble(p, e, results, o)
	if err := writeManifest(filepath.Join(o.out, "manifest.json"), m); err != nil {
		return err
	}
	var gen, ex, sk, failed int
	var size int64
	for rel, r := range results {
		switch r.st {
		case stGenerated:
			gen++
		case stExists:
			ex++
		case stSkipped:
			sk++
		case stFailed:
			failed++
			fmt.Fprintf(stderr, "FAILED %s: %s\n", rel, r.reason)
		}
		if r.st == stGenerated || r.st == stExists {
			if st, err := os.Stat(filepath.Join(o.out, rel)); err == nil {
				size += st.Size()
			}
		}
	}
	fmt.Fprintf(stdout, "done in %s: %d generated, %d existing, %d skipped, %d failed, %.1f MB; manifest %s\n",
		time.Since(start).Round(time.Millisecond), gen, ex, sk, failed, float64(size)/1e6, filepath.Join(o.out, "manifest.json"))
	for _, s := range m.Skipped {
		fmt.Fprintf(stdout, "  skipped %s: %s\n", s.Path, s.Reason)
	}
	if failed > 0 {
		return fmt.Errorf("%d files failed", failed)
	}
	if o.verify {
		return verify(ctx, e, o.out, m, stdout)
	}
	return nil
}

// selectJobs applies -only and pulls in dependencies of selected jobs.
func selectJobs(p *plan, match *regexp.Regexp) []*job {
	if match == nil {
		return p.jobs
	}
	want := map[string]bool{}
	for _, j := range p.jobs {
		if match.MatchString(j.rel) {
			want[j.rel] = true
			for _, d := range j.deps {
				want[d] = true
			}
		}
	}
	var out []*job
	for _, j := range p.jobs {
		if want[j.rel] {
			out = append(out, j)
		}
	}
	return out
}

// execute runs the jobs, inputs first, with bounded parallelism.
func execute(ctx context.Context, e *env, o options, jobs []*job, stdout io.Writer) map[string]result {
	results := map[string]result{}
	var mu sync.Mutex
	for phase := 0; phase <= 1; phase++ {
		ch := make(chan *job)
		var wg sync.WaitGroup
		for i := 0; i < o.jobs; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range ch {
					r := runJob(ctx, e, o, j)
					mu.Lock()
					results[j.rel] = r
					if r.st == stSkipped || r.st == stFailed {
						fmt.Fprintf(stdout, "%-7s %s: %s\n", map[status]string{stSkipped: "skip", stFailed: "FAIL"}[r.st], j.rel, r.reason)
					} else if r.st == stGenerated && j.kind != "text" {
						fmt.Fprintf(stdout, "ok      %s (%s)\n", j.rel, r.took.Round(time.Millisecond))
					}
					mu.Unlock()
				}
			}()
		}
		for _, j := range jobs {
			if j.phase == phase {
				ch <- j
			}
		}
		close(ch)
		wg.Wait()
	}
	return results
}

func runJob(ctx context.Context, e *env, o options, j *job) result {
	dst := filepath.Join(o.out, filepath.FromSlash(j.rel))
	if !o.force {
		if st, err := os.Stat(dst); err == nil && (st.Size() > 0 || j.allowEmpty) {
			return result{st: stExists}
		}
	}
	if reason := j.check(e); reason != "" {
		return result{st: stSkipped, reason: reason}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return result{st: stFailed, reason: err.Error()}
	}
	// A temp name with the same extension keeps ffmpeg's format detection and
	// means an interrupted run never leaves a half-written fixture behind.
	tmp := filepath.Join(filepath.Dir(dst), ".tmp-"+filepath.Base(dst))
	t0 := time.Now()
	err := j.run(ctx, e, o.out, tmp)
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		if j.optional {
			return result{st: stSkipped, reason: "ffmpeg could not encode it: " + err.Error()}
		}
		return result{st: stFailed, reason: err.Error()}
	}
	return result{st: stGenerated, took: time.Since(t0)}
}

// assemble fills the manifest from the plan and what exists on disk, so a
// partial -only run does not hide files an earlier run produced.
func assemble(p *plan, e *env, results map[string]result, o options) *manifest.Manifest {
	m := p.m
	m.Version = manifest.SchemaVersion
	m.Generator = "mediavault tools/fixtures"
	m.FFmpeg = e.version
	for _, j := range p.jobs {
		r, ran := results[j.rel]
		present := ran && (r.st == stGenerated || r.st == stExists)
		if !ran {
			if st, err := os.Stat(filepath.Join(o.out, filepath.FromSlash(j.rel))); err == nil && (st.Size() > 0 || j.allowEmpty) {
				present = true
			} else if reason := j.check(e); reason != "" {
				r = result{st: stSkipped, reason: reason}
			} else {
				r = result{st: stFailed} // not generated yet
			}
		}
		switch {
		case present:
			if f, ok := p.files[j.rel]; ok {
				m.Files = append(m.Files, f)
			}
			if im, ok := p.images[j.rel]; ok {
				m.Images = append(m.Images, im)
			}
		case r.st == stSkipped:
			m.Skipped = append(m.Skipped, manifest.Skipped{Path: j.rel, Reason: r.reason})
		default:
			m.Partial = true
		}
	}
	pruneSkippedImages(&m)
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	sort.Slice(m.Images, func(i, j int) bool { return m.Images[i].Path < m.Images[j].Path })
	sort.Slice(m.Skipped, func(i, j int) bool { return m.Skipped[i].Path < m.Skipped[j].Path })
	sort.Slice(m.Ignored, func(i, j int) bool { return m.Ignored[i].Path < m.Ignored[j].Path })
	sort.Slice(m.Problems, func(i, j int) bool { return m.Problems[i].Path < m.Problems[j].Path })
	// Always emit arrays, not null, for readers in other languages.
	if m.Files == nil {
		m.Files = []manifest.MediaFile{}
	}
	if m.Images == nil {
		m.Images = []manifest.Image{}
	}
	if m.Skipped == nil {
		m.Skipped = []manifest.Skipped{}
	}
	return &m
}

func writeManifest(path string, m *manifest.Manifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// pruneSkippedImages drops references to images this machine could not
// make (an ffmpeg without libwebp, say) from the library entities: the
// manifest says what a correct scan concludes, and a scan of a folder with
// no local thumbnail must fall back to a frame grab, not find a file that
// was never written. The skip itself stays listed in Skipped.
func pruneSkippedImages(m *manifest.Manifest) {
	gone := map[string]bool{}
	for _, s := range m.Skipped {
		gone[s.Path] = true
	}
	if len(gone) == 0 {
		return
	}
	keep := func(arts []manifest.Artwork) []manifest.Artwork {
		var out []manifest.Artwork
		for _, a := range arts {
			if !gone[a.Path] {
				out = append(out, a)
			}
		}
		return out
	}
	libs := slices.Clone(m.Libraries)
	for li := range libs {
		l := &libs[li]
		l.Movies = slices.Clone(l.Movies)
		for i := range l.Movies {
			l.Movies[i].Artwork = keep(l.Movies[i].Artwork)
		}
		l.Series = slices.Clone(l.Series)
		for i := range l.Series {
			s := &l.Series[i]
			s.Artwork = keep(s.Artwork)
			s.Seasons = slices.Clone(s.Seasons)
			for j := range s.Seasons {
				s.Seasons[j].Artwork = keep(s.Seasons[j].Artwork)
			}
			s.Episodes = slices.Clone(s.Episodes)
			for j := range s.Episodes {
				if gone[s.Episodes[j].Thumb] {
					s.Episodes[j].Thumb = ""
				}
			}
		}
		l.Channels = slices.Clone(l.Channels)
		for i := range l.Channels {
			c := &l.Channels[i]
			c.Artwork = keep(c.Artwork)
			c.Videos = slices.Clone(c.Videos)
			for j := range c.Videos {
				if gone[c.Videos[j].Thumb] {
					c.Videos[j].Thumb = ""
				}
			}
		}
	}
	m.Libraries = libs
}
