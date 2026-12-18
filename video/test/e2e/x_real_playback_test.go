package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Real playback on this machine: the phase 2 check as far as it can be
// automated without a person watching. It signs in through the real binaries,
// scans the fixture library, then for every playable item and every device
// profile downloads everything a player would and decodes it with ffmpeg.
//
//	E2E_BINDIR=<dir with mediavault-video mediavault-media mediavaultctl fixtures> \
//	  go test ./test/e2e -run TestXRealPlayback -v -timeout 60m
//
// AVFoundation's verdict comes from test/e2e/avcheck/avcheck.swift (run by
// TestXRealPlayback/avfoundation; set AVCHECK=<compiled binary> to reuse a build).

var devProfiles = []string{"iphone", "ipad", "mac", "appletv-hd", "appletv-4k", "limited", "h264-1080"}

// ---- small HTTP client for signed URLs: no redirects, no credentials ----

type fetched struct {
	status int
	hdr    http.Header
	body   []byte
	err    error
}

func (st *stack) fetchSigned(method, path string, hdr ...string) fetched {
	req, err := http.NewRequest(method, st.base+path, nil)
	if err != nil {
		return fetched{err: err}
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	for try := 0; ; try++ {
		resp, err := plain.Do(req)
		if err != nil {
			return fetched{err: err}
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 429 && try < 30 {
			time.Sleep(time.Second)
			continue
		}
		return fetched{status: resp.StatusCode, hdr: resp.Header, body: b, err: err}
	}
}

// ---- playlists ----

type hlsSeg struct {
	uri string // path on the server
	dur float64
}

type hlsRend struct {
	kind, name string // video, audio, subtitles
	path       string
	mapPath    string
	segs       []hlsSeg
	lang       string
}

var attrRE = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func attrs(s string) map[string]string {
	m := map[string]string{}
	for _, a := range attrRE.FindAllStringSubmatch(s, -1) {
		m[a[1]] = strings.Trim(a[2], `"`)
	}
	return m
}

func resolvePath(base, ref string) string {
	bu, _ := url.Parse(base)
	r, _ := url.Parse(ref)
	return bu.ResolveReference(r).Path
}

type hlsMasterInfo struct {
	variants []map[string]string
	media    []map[string]string
	rends    []hlsRend
}

func (st *stack) walkMaster(masterPath string) (*hlsMasterInfo, error) {
	f := st.fetchSigned("GET", masterPath)
	if f.err != nil || f.status != 200 {
		return nil, fmt.Errorf("master: %v %d", f.err, f.status)
	}
	mi := &hlsMasterInfo{}
	lines := strings.Split(string(f.body), "\n")
	type ref struct{ kind, name, uri, lang string }
	var refs []ref
	for i, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "#EXT-X-MEDIA:"):
			a := attrs(strings.TrimPrefix(l, "#EXT-X-MEDIA:"))
			mi.media = append(mi.media, a)
			if a["URI"] != "" {
				refs = append(refs, ref{strings.ToLower(a["TYPE"]), a["NAME"], a["URI"], a["LANGUAGE"]})
			}
		case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
			a := attrs(strings.TrimPrefix(l, "#EXT-X-STREAM-INF:"))
			mi.variants = append(mi.variants, a)
			if i+1 < len(lines) {
				refs = append(refs, ref{"video", a["RESOLUTION"], strings.TrimSpace(lines[i+1]), ""})
			}
		}
	}
	seen := map[string]bool{}
	for _, r := range refs {
		p := resolvePath(masterPath, r.uri)
		if seen[p] {
			continue
		}
		seen[p] = true
		pf := st.fetchSigned("GET", p)
		if pf.err != nil || pf.status != 200 {
			return mi, fmt.Errorf("playlist %s: %v %d", shortPath(p), pf.err, pf.status)
		}
		rd := hlsRend{kind: r.kind, name: r.name, path: p, lang: r.lang}
		var dur float64
		for _, l := range strings.Split(string(pf.body), "\n") {
			l = strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(l, "#EXT-X-MAP:"):
				rd.mapPath = resolvePath(p, attrs(strings.TrimPrefix(l, "#EXT-X-MAP:"))["URI"])
			case strings.HasPrefix(l, "#EXTINF:"):
				dur, _ = strconv.ParseFloat(strings.TrimSuffix(strings.Split(strings.TrimPrefix(l, "#EXTINF:"), ",")[0], ","), 64)
			case l != "" && !strings.HasPrefix(l, "#"):
				rd.segs = append(rd.segs, hlsSeg{resolvePath(p, l), dur})
			}
		}
		mi.rends = append(mi.rends, rd)
	}
	return mi, nil
}

func shortPath(p string) string {
	parts := strings.SplitN(strings.TrimPrefix(p, "/api/v1/play/"), "/", 3)
	if len(parts) == 3 {
		return parts[2]
	}
	return p
}

// ---- tools ----

func runTool(d time.Duration, name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	return o.String(), e.String(), err
}

type pkt struct {
	pts, dts, dur float64
	key           bool
}

// packetsOf runs ffprobe over a file and returns its packets sorted by pts.
func packetsOf(path string) ([]pkt, error) {
	out, errs, err := runTool(2*time.Minute, "ffprobe", "-v", "error", "-show_entries", "packet=pts_time,dts_time,duration_time,flags", "-of", "csv=p=0", path)
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %v %s", err, errs)
	}
	var ps []pkt
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(l), ",")
		if len(f) < 4 {
			continue
		}
		p := pkt{key: strings.HasPrefix(f[3], "K")}
		p.pts, _ = strconv.ParseFloat(f[0], 64)
		p.dts, _ = strconv.ParseFloat(f[1], 64)
		p.dur, _ = strconv.ParseFloat(f[2], 64)
		ps = append(ps, p)
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].pts < ps[j].pts })
	return ps, nil
}

type span struct {
	start, end, maxGap, step float64
	n                        int
}

func spanOf(ps []pkt) span {
	var s span
	if len(ps) == 0 {
		return s
	}
	s.n = len(ps)
	s.start = ps[0].pts
	var steps []float64
	for i, p := range ps {
		e := p.pts + p.dur
		if e > s.end {
			s.end = e
		}
		if i > 0 {
			steps = append(steps, p.pts-ps[i-1].pts)
		}
	}
	if len(steps) > 0 {
		c := append([]float64(nil), steps...)
		sort.Float64s(c)
		s.step = c[len(c)/2]
		for _, g := range steps {
			if g-s.step > s.maxGap {
				s.maxGap = g - s.step
			}
		}
	}
	if s.end == 0 || s.end < ps[len(ps)-1].pts {
		s.end = ps[len(ps)-1].pts + s.step
	}
	return s
}

func framemd5(path string) (string, error) {
	out, errs, err := runTool(3*time.Minute, "ffmpeg", "-v", "error", "-i", path, "-map", "0", "-f", "framemd5", "-")
	if err != nil || strings.TrimSpace(errs) != "" {
		return "", fmt.Errorf("ffmpeg framemd5: %v %s", err, errs)
	}
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			keep = append(keep, l)
		}
	}
	h := sha256.Sum256([]byte(strings.Join(keep, "\n")))
	return fmt.Sprintf("%d frames %s", len(keep), hex.EncodeToString(h[:6])), nil
}

// ---- fMP4 timeline: tfdt of each fragment against the playlist ----

func boxes(b []byte) (out []struct {
	typ  string
	body []byte
}) {
	for len(b) >= 8 {
		sz := int(binary.BigEndian.Uint32(b))
		hdr := 8
		if sz == 1 && len(b) >= 16 {
			sz = int(binary.BigEndian.Uint64(b[8:]))
			hdr = 16
		}
		if sz < hdr || sz > len(b) {
			if sz == 0 {
				sz = len(b)
			} else {
				return
			}
		}
		out = append(out, struct {
			typ  string
			body []byte
		}{string(b[4:8]), b[hdr:sz]})
		b = b[sz:]
	}
	return
}

func boxFind(b []byte, path ...string) []byte {
	for _, bx := range boxes(b) {
		if bx.typ == path[0] {
			if len(path) == 1 {
				return bx.body
			}
			if r := boxFind(bx.body, path[1:]...); r != nil {
				return r
			}
		}
	}
	return nil
}

func timescaleOf(init []byte) uint32 {
	mdhd := boxFind(init, "moov", "trak", "mdia", "mdhd")
	if len(mdhd) < 24 {
		return 0
	}
	if mdhd[0] == 1 {
		return binary.BigEndian.Uint32(mdhd[20:])
	}
	return binary.BigEndian.Uint32(mdhd[12:])
}

func baseDecodeTime(seg []byte, ts uint32) (float64, bool) {
	tfdt := boxFind(seg, "moof", "traf", "tfdt")
	if len(tfdt) < 8 || ts == 0 {
		return 0, false
	}
	if tfdt[0] == 1 {
		return float64(binary.BigEndian.Uint64(tfdt[4:])) / float64(ts), true
	}
	return float64(binary.BigEndian.Uint32(tfdt[4:])) / float64(ts), true
}

// presentationSpan returns the presentation span [start, end) in seconds of
// a rendition's init segment and media segments, computed from the boxes as
// ISO BMFF defines it (CT = tfdt + preceding durations + composition
// offset, minus the edit list's media time), which is what AVFoundation
// does. ffprobe's pts cannot be used for this: with negative composition
// offsets (video with B-frames) its MP4 demuxer adds the largest negative
// offset of a fragment to every presentation time, so a video track that
// starts at 0 reads as starting one or two frames late.
func presentationSpan(init []byte, segs [][]byte) (start, end float64, ok bool) {
	ts := timescaleOf(init)
	if ts == 0 {
		return 0, 0, false
	}
	var defDur, editStart int64
	if trex := boxFind(init, "moov", "mvex", "trex"); len(trex) >= 16 {
		defDur = int64(binary.BigEndian.Uint32(trex[12:]))
	}
	if elst := boxFind(init, "moov", "trak", "edts", "elst"); len(elst) >= 8 {
		p := elst[8:]
		for i := uint32(0); i < binary.BigEndian.Uint32(elst[4:]); i++ {
			var mt int64
			if elst[0] == 1 && len(p) >= 20 {
				mt, p = int64(binary.BigEndian.Uint64(p[8:])), p[20:]
			} else if elst[0] == 0 && len(p) >= 12 {
				mt, p = int64(int32(binary.BigEndian.Uint32(p[4:]))), p[12:]
			} else {
				break
			}
			if mt >= 0 { // -1 is an empty edit
				editStart = mt
				break
			}
		}
	}
	lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
	for _, seg := range segs {
		for _, moof := range boxes(seg) {
			if moof.typ != "moof" {
				continue
			}
			for _, traf := range boxes(moof.body) {
				if traf.typ != "traf" {
					continue
				}
				dd := defDur
				if tfhd := boxFind(traf.body, "tfhd"); len(tfhd) >= 8 {
					fl := binary.BigEndian.Uint32(tfhd) & 0xffffff
					p := 8
					if fl&0x01 != 0 {
						p += 8
					}
					if fl&0x02 != 0 {
						p += 4
					}
					if fl&0x08 != 0 && len(tfhd) >= p+4 {
						dd = int64(binary.BigEndian.Uint32(tfhd[p:]))
					}
				}
				tfdt := boxFind(traf.body, "tfdt")
				var dt int64
				switch {
				case len(tfdt) >= 12 && tfdt[0] == 1:
					dt = int64(binary.BigEndian.Uint64(tfdt[4:]))
				case len(tfdt) >= 8:
					dt = int64(binary.BigEndian.Uint32(tfdt[4:]))
				default:
					return 0, 0, false
				}
				for _, trun := range boxes(traf.body) {
					b := trun.body
					if trun.typ != "trun" || len(b) < 8 {
						continue
					}
					fl := binary.BigEndian.Uint32(b) & 0xffffff
					n := int(binary.BigEndian.Uint32(b[4:]))
					p := 8
					if fl&0x01 != 0 {
						p += 4
					}
					if fl&0x04 != 0 {
						p += 4
					}
					per := 0
					for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
						if fl&bit != 0 {
							per += 4
						}
					}
					if len(b) < p+n*per {
						return 0, 0, false
					}
					for i := 0; i < n; i++ {
						dur, cts := dd, int64(0)
						if fl&0x100 != 0 {
							dur = int64(binary.BigEndian.Uint32(b[p:]))
							p += 4
						}
						if fl&0x200 != 0 {
							p += 4
						}
						if fl&0x400 != 0 {
							p += 4
						}
						if fl&0x800 != 0 {
							if b[0] == 1 {
								cts = int64(int32(binary.BigEndian.Uint32(b[p:])))
							} else {
								cts = int64(binary.BigEndian.Uint32(b[p:]))
							}
							p += 4
						}
						pt := dt + cts - editStart
						lo, hi = min(lo, pt), max(hi, pt+dur)
						dt += dur
					}
				}
			}
		}
	}
	if lo > hi {
		return 0, 0, false
	}
	return float64(lo) / float64(ts), float64(hi) / float64(ts), true
}

// ---- WebVTT ----

var cueRE = regexp.MustCompile(`^((?:\d+:)?\d{2}:\d{2}\.\d{3}) --> ((?:\d+:)?\d{2}:\d{2}\.\d{3})`)

func vttTime(s string) float64 {
	parts := strings.Split(s, ":")
	var t float64
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		t = t*60 + v
	}
	return t
}

func checkVTT(body []byte, durS float64) []string {
	var probs []string
	s := strings.TrimPrefix(string(body), "\ufeff")
	if !strings.HasPrefix(s, "WEBVTT") {
		return []string{"no WEBVTT header"}
	}
	last := -1.0
	n := 0
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		m := cueRE.FindStringSubmatch(l)
		if m == nil {
			if strings.Contains(l, "-->") {
				probs = append(probs, fmt.Sprintf("unparseable cue timing %q", l))
			}
			continue
		}
		n++
		a, b := vttTime(m[1]), vttTime(m[2])
		if b <= a {
			probs = append(probs, fmt.Sprintf("cue %d ends (%.3f) before it starts (%.3f)", n, b, a))
		}
		if a < last {
			probs = append(probs, fmt.Sprintf("cue %d starts at %.3f, before the previous cue's start %.3f", n, a, last))
		}
		if a > durS+0.5 || b > durS+1.0 {
			probs = append(probs, fmt.Sprintf("cue %d (%.3f-%.3f) is outside the duration %.3f", n, a, b, durS))
		}
		last = a
	}
	return probs
}

// ---- processes ----

// descendantsOf lists commands of every process below pid.
func descendantsOf(pid int) []string {
	out, _, _ := runTool(10*time.Second, "ps", "-axo", "pid=,ppid=,command=")
	type pr struct {
		pid, ppid int
		cmd       string
	}
	var all []pr
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		a, _ := strconv.Atoi(f[0])
		b, _ := strconv.Atoi(f[1])
		all = append(all, pr{a, b, strings.Join(f[2:], " ")})
	}
	set := map[int]bool{pid: true}
	for changed := true; changed; {
		changed = false
		for _, p := range all {
			if set[p.ppid] && !set[p.pid] {
				set[p.pid] = true
				changed = true
			}
		}
	}
	var res []string
	for _, p := range all {
		if set[p.pid] && p.pid != pid {
			res = append(res, fmt.Sprintf("%d %s", p.pid, truncate(p.cmd, 160)))
		}
	}
	return res
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func dirEntries(dir string) []string {
	var out []string
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && p != dir {
			out = append(out, strings.TrimPrefix(p, dir))
		}
		return nil
	})
	return out
}

// waitIdle waits up to d for the worker to hold no child process and an
// empty scratch directory; it returns how long that took and what was left.
// The worker works inside its own subdirectory of the configured scratch
// directory, which must exist (it is created at start-up) and be empty.
func (st *stack) waitIdle(d time.Duration) (time.Duration, []string, []string) {
	t0 := time.Now()
	scratch := filepath.Join(st.dir, "scratch", "mediavault-media")
	for {
		procs := descendantsOf(st.worker.cmd.Process.Pid)
		files := dirEntries(scratch)
		if fi, err := os.Stat(scratch); err != nil || !fi.IsDir() {
			files = append(files, "(worker scratch directory "+scratch+" missing)")
		}
		if (len(procs) == 0 && len(files) == 0) || time.Since(t0) > d {
			return time.Since(t0), procs, files
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ---- the test ----

type tryResult struct {
	ps   playSessionJSON
	code string // "", or the problem code of a refusal
	err  string
}

func (st *stack) tryPlay(profile, item, devProfile, prefer string, more ...string) tryResult {
	args := []string{"--json", "play", item, "--device-profile", devProfile, "--prefer", prefer}
	args = append(args, more...)
	r := st.ctl(profile, args...)
	var res tryResult
	if r.code != 0 {
		res.err = strings.TrimSpace(r.err)
		if strings.Contains(r.err, "playback_unsupported") {
			res.code = "playback_unsupported"
		} else {
			res.code = "error"
		}
		return res
	}
	if err := json.Unmarshal([]byte(r.out), &res.ps); err != nil {
		res.code, res.err = "error", err.Error()
	}
	return res
}

type itemInfo struct {
	aItem
	durS     float64
	versions int
	video    string
	audio    string
	// versionList is every version of the item (the matrix plays the
	// first; the lossless-audio subtest plays any with such audio).
	versionList []aVersion
	subs        int
}

// flacProfiles are the device profiles that list flac among their audio
// codecs (internal/ctl's deviceProfiles), with their channel caps.
var flacProfiles = map[string]int{"iphone": 6, "ipad": 6, "mac": 8, "appletv-4k": 8, "h264-1080": 6}

// losslessAudio reports whether source audio codec c goes to FLAC for a
// client that takes FLAC.
func losslessAudio(c string) bool {
	return c == "truehd" || c == "mlp" || c == "dts" || strings.HasPrefix(c, "pcm_")
}

// checkLosslessAudio: in HLS, TrueHD, MLP, DTS and PCM audio of version v
// goes to FLAC for a profile that lists flac and is not capped at stereo,
// and never to FLAC otherwise.
func checkLosslessAudio(t *testing.T, name string, v aVersion, prof string, ps playSessionJSON) {
	t.Helper()
	if ps.Mode != "hls" || len(ps.AudioTracks) != len(v.Audio) {
		return
	}
	for i, a := range ps.AudioTracks {
		src := v.Audio[i].Codec
		lossless := losslessAudio(src)
		maxCh, takesFLAC := flacProfiles[prof]
		switch {
		case lossless && takesFLAC:
			want := min(v.Audio[i].Channels, maxCh)
			if a.Delivery != "flac" || a.Codec != "flac" || a.Channels != want {
				t.Errorf("%s: %s audio track %d delivered as %s %s %dch, want flac %dch", name, src, a.Stream, a.Delivery, a.Codec, a.Channels, want)
			}
		case lossless && a.Delivery == "copy":
			t.Errorf("%s: %s audio track %d copied", name, src, a.Stream)
		case !takesFLAC && a.Delivery == "flac":
			t.Errorf("%s: audio track %d delivered as flac to a profile without it", name, a.Stream)
		}
	}
}

type matrixRow struct{ item, profile, mode, note string }

func TestXRealPlayback(t *testing.T) {
	skipIfNeeded(t)
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	st := newStack(t)
	st.startWorker()
	st.startServer()

	// ---- sign in, claim, libraries, scans ----
	var code string
	for i := 0; i < 50 && code == ""; i++ {
		if m := setupCodeRE.FindStringSubmatch(st.server.log.String()); m != nil {
			code = m[1]
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code == "" {
		t.Fatal("no setup code")
	}
	for _, d := range []struct{ profile, device string }{{"a", "alice mac"}, {"b", "alice phone"}, {"c", "alice tv"}, {"d", "alice ipad"}} {
		if r := st.login(d.profile, "sub-alice", "Alice Admin", d.device); r.code != 0 {
			t.Fatalf("login %s: %s", d.profile, r)
		}
	}
	var me user
	st.ctlJSON("a", &me, "whoami")
	st.mustCtl("a", "setup", "claim", code)
	libs := append([]struct{ name, kind, folder string }{}, libSpecs...)
	libs = append(libs, struct{ name, kind, folder string }{"Codecs", "movies", "fx:codecs"})
	for _, l := range libs {
		var lib libJSON
		st.ctlJSON("a", &lib, "admin", "libraries", "create", "--name", l.name, "--kind", l.kind, "--folder", l.folder)
		st.ids["lib:"+l.name] = lib.ID
	}
	st.mustCtl("a", "admin", "users", "set-libraries", "--all", me.ID)
	for _, l := range libs {
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", l.name)
		t.Logf("scan %-8s state=%s seen=%d added=%d items+%d", l.name, s.State, s.FilesSeen, s.FilesAdded, s.ItemsAdded)
	}

	// ---- the library of playable items ----
	var items []itemInfo
	for _, l := range libs {
		for _, kind := range []string{"movie", "episode", "video", "extra"} {
			r := st.ctl("a", "--json", "items", "--library", st.ids["lib:"+l.name], "--kind", kind, "--all", "--limit", "200")
			if r.code != 0 {
				continue
			}
			var pg pageOf[aItem]
			if json.Unmarshal([]byte(r.out), &pg) != nil {
				continue
			}
			for _, it := range pg.Items {
				d := st.detail("a", it.ID)
				if len(d.Versions) == 0 || d.Versions[0].Missing {
					continue
				}
				ii := itemInfo{aItem: d.aItem, versions: len(d.Versions), durS: float64(d.Versions[0].Duration) / 1000}
				ii.Title = l.name + "/" + d.Title
				if len(d.Versions[0].Parts) > 1 {
					// The session plays one part; the item's duration is the sum.
					ii.durS = 0
				}
				if len(d.Versions[0].Video) > 0 {
					v := d.Versions[0].Video[0]
					ii.video = fmt.Sprintf("%s %dx%d %db %s", v.Codec, v.Width, v.Height, v.BitDepth, v.Range)
				}
				for _, a := range d.Versions[0].Audio {
					ii.audio += fmt.Sprintf("%s/%dch ", a.Codec, a.Channels)
				}
				ii.versionList = d.Versions
				ii.subs = len(d.Versions[0].Subs)
				items = append(items, ii)
			}
		}
	}
	if len(items) == 0 {
		t.Fatal("no playable items")
	}
	t.Logf("%d playable items", len(items))

	// Fixture files by checksum, so a direct-play download can be matched to
	// the file it must equal without knowing paths.
	fileBySHA := map[string]string{}
	filepath.Walk(fxDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			ext := strings.ToLower(filepath.Ext(p))
			if ext == ".mp4" || ext == ".mkv" || ext == ".mov" || ext == ".m4v" {
				if b, err := os.ReadFile(p); err == nil {
					h := sha256.Sum256(b)
					fileBySHA[hex.EncodeToString(h[:])] = p
				}
			}
		}
		return nil
	})

	work := t.TempDir()
	var matrix []matrixRow
	chosen := map[string]bool{} // items whose seek test ran
	maxItems, _ := strconv.Atoi(os.Getenv("XREAL_MAX_ITEMS"))

	for idx, it := range items {
		if maxItems > 0 && idx >= maxItems {
			break
		}
		for _, prof := range devProfiles {
			for _, prefer := range []string{"auto", "hls"} {
				if prefer == "hls" && prof != "iphone" && prof != "limited" {
					continue
				}
				name := fmt.Sprintf("%s [%s] %s prefer=%s", it.Title, it.video, prof, prefer)
				res := st.tryPlay("a", it.ID, prof, prefer)
				if res.code != "" {
					matrix = append(matrix, matrixRow{it.Title, prof + "/" + prefer, res.code, truncate(res.err, 100)})
					if res.code == "error" {
						t.Errorf("%s: play: %s", name, res.err)
					}
					continue
				}
				ps := res.ps
				matrix = append(matrix, matrixRow{it.Title, prof + "/" + prefer, ps.Mode, ""})
				checkLosslessAudio(t, name, it.versionList[0], prof, ps)
				switch ps.Mode {
				case "direct":
					st.xDirect(t, name, ps, fileBySHA)
				case "hls":
					dir := filepath.Join(work, fmt.Sprintf("s%d", idx), prof+"-"+prefer)
					os.MkdirAll(dir, 0o755)
					info := st.xHLS(t, name, ps, it.durS, dir, nil)
					if !chosen[it.ID] && info != nil {
						chosen[it.ID] = true
						// seek test: a fresh session fetched out of order must
						// give the same frames as the in-order fetch above.
						st.mustCtl("a", "stop", ps.ID)
						res2 := st.tryPlay("a", it.ID, prof, prefer)
						if res2.code == "" {
							dir2 := filepath.Join(work, fmt.Sprintf("s%d", idx), prof+"-"+prefer+"-ooo")
							os.MkdirAll(dir2, 0o755)
							st.xSeek(t, name, res2.ps, dir, dir2)
							ps = res2.ps
						}
					}
				}
				st.xSubtitles(t, name, ps, it.durS)
				st.mustCtl("a", "stop", ps.ID)
				os.RemoveAll(filepath.Join(work, fmt.Sprintf("s%d", idx)))
			}
		}
	}

	var sb strings.Builder
	for _, m := range matrix {
		fmt.Fprintf(&sb, "%-60s %-18s %-22s %s\n", m.item, m.profile, m.mode, m.note)
	}
	t.Logf("decision matrix:\n%s", sb.String())

	// (e) nothing left behind.
	t.Run("cleanup", func(t *testing.T) {
		d, procs, files := st.waitIdle(90 * time.Second)
		t.Logf("worker idle after %s (procs %v, scratch %v)", d.Round(time.Second), procs, files)
		if len(procs) > 0 {
			t.Errorf("processes left under the worker 90 s after every session was stopped: %v", procs)
		}
		if len(files) > 0 {
			t.Errorf("scratch not empty 90 s after every session was stopped: %v", files)
		}
	})

	t.Run("lossless audio as flac", func(t *testing.T) {
		st.xLosslessAudio(t, items, work)
	})

	t.Run("transcode", func(t *testing.T) {
		st.xTranscode(t, items, work)
	})

	t.Run("cleanup mid-play", func(t *testing.T) {
		st.xCleanupMidPlay(t, items)
	})

	t.Run("abandoned session", func(t *testing.T) {
		st.xAbandoned(t, items)
	})

	t.Run("mediastreamvalidator", func(t *testing.T) {
		if _, err := exec.LookPath("mediastreamvalidator"); err != nil {
			t.Skip("mediastreamvalidator is not installed (Apple's HTTP Live Streaming tools); not downloaded")
		}
		seen := map[string]bool{}
		for _, it := range items {
			if seen[it.ID] {
				continue
			}
			res := st.tryPlay("a", it.ID, "appletv-4k", "hls")
			if res.code != "" {
				continue
			}
			seen[it.ID] = true
			out, errs, err := runTool(3*time.Minute, "mediastreamvalidator", "-t", "5", st.base+res.ps.URL)
			t.Logf("%s:\n%s%s", it.Title, tail(out, 3000), errs)
			if err != nil || strings.Contains(out, "MUST FIX") {
				t.Errorf("%s: mediastreamvalidator: %v", it.Title, err)
			}
			st.mustCtl("a", "stop", res.ps.ID)
		}
	})

	t.Run("avfoundation", func(t *testing.T) {
		st.xAVFoundation(t, items)
	})
}

// xDirect: Range requests reassemble to the exact file.
func (st *stack) xDirect(t *testing.T, name string, ps playSessionJSON, fileBySHA map[string]string) {
	head := st.fetchSigned("HEAD", ps.URL)
	if head.err != nil || head.status != 200 {
		t.Errorf("%s: HEAD file: %v %d", name, head.err, head.status)
		return
	}
	size, _ := strconv.ParseInt(head.hdr.Get("Content-Length"), 10, 64)
	if size <= 0 || head.hdr.Get("Accept-Ranges") != "bytes" {
		t.Errorf("%s: HEAD: Content-Length %q Accept-Ranges %q", name, head.hdr.Get("Content-Length"), head.hdr.Get("Accept-Ranges"))
		return
	}
	var all []byte
	// Irregular chunks, back to front for one of them, then reassembled in order.
	chunk := int64(1 << 14)
	type piece struct {
		off int64
		b   []byte
	}
	var pieces []piece
	for off := int64(0); off < size; {
		n := min(chunk, size-off)
		f := st.fetchSigned("GET", ps.URL, "Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
		if f.err != nil || f.status != 206 || int64(len(f.body)) != n || f.hdr.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", off, off+n-1, size) {
			t.Errorf("%s: Range %d-%d: %v %d %d bytes Content-Range %q", name, off, off+n-1, f.err, f.status, len(f.body), f.hdr.Get("Content-Range"))
			return
		}
		pieces = append(pieces, piece{off, f.body})
		off += n
		chunk = chunk*3/2 + 17 // irregular, growing
	}
	for _, p := range pieces {
		all = append(all, p.b...)
	}
	h := sha256.Sum256(all)
	sum := hex.EncodeToString(h[:])
	if _, ok := fileBySHA[sum]; !ok {
		t.Errorf("%s: %d ranged bytes reassemble to sha256 %s, which is no fixture file", name, len(all), sum[:12])
	}
	// open-ended, suffix, and a whole-file GET
	if f := st.fetchSigned("GET", ps.URL, "Range", "bytes=-100"); f.status != 206 || !bytes.Equal(f.body, all[len(all)-100:]) {
		t.Errorf("%s: suffix range: %d %d bytes", name, f.status, len(f.body))
	}
	if f := st.fetchSigned("GET", ps.URL, "Range", fmt.Sprintf("bytes=%d-", size/2)); f.status != 206 || !bytes.Equal(f.body, all[size/2:]) {
		t.Errorf("%s: open-ended range: %d %d bytes", name, f.status, len(f.body))
	}
	if f := st.fetchSigned("GET", ps.URL); f.status != 200 || !bytes.Equal(f.body, all) {
		t.Errorf("%s: whole GET: %d, %d bytes (want %d, same bytes)", name, f.status, len(f.body), len(all))
	}
	if f := st.fetchSigned("GET", ps.URL, "Range", fmt.Sprintf("bytes=%d-", size)); f.status != 416 {
		t.Errorf("%s: range past the end: %d, want 416", name, f.status)
	}
	// If-Range with a wrong validator gives the whole file.
	if f := st.fetchSigned("GET", ps.URL, "Range", "bytes=0-9", "If-Range", `"nope"`); f.status != 200 {
		t.Logf("NOTE %s: If-Range with a wrong validator answered %d", name, f.status)
	}
}

// download fetches init and every segment of a rendition, in order, into one
// file, returning the bytes of each segment.
func (st *stack) download(t *testing.T, name string, rd hlsRend, path string) ([][]byte, []byte, bool) {
	init := st.fetchSigned("GET", rd.mapPath)
	if init.err != nil || init.status != 200 {
		t.Errorf("%s: %s init: %v %d", name, rd.name, init.err, init.status)
		return nil, nil, false
	}
	var segs [][]byte
	buf := append([]byte(nil), init.body...)
	for i, s := range rd.segs {
		f := st.fetchSigned("GET", s.uri)
		if f.err != nil || f.status != 200 || len(f.body) == 0 {
			t.Errorf("%s: %s segment %d: %v %d", name, rd.name, i, f.err, f.status)
			return nil, nil, false
		}
		segs = append(segs, f.body)
		buf = append(buf, f.body...)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return segs, init.body, true
}

type renditionStats struct {
	kind, name string
	span       span
	tfdtMax    float64
}

// xHLS downloads and decodes everything an HLS session hands out.
func (st *stack) xHLS(t *testing.T, name string, ps playSessionJSON, itemDur float64, dir string, _ any) []renditionStats {
	mi, err := st.walkMaster(ps.URL)
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return nil
	}
	var stats []renditionStats
	var videoFrame float64
	for _, rd := range mi.rends {
		if rd.kind == "subtitles" {
			continue
		}
		label := fmt.Sprintf("%s: %s %s", name, rd.kind, rd.name)
		path := filepath.Join(dir, fmt.Sprintf("%s-%d.mp4", rd.kind, len(stats)))
		segs, init, ok := st.download(t, name, rd, path)
		if !ok {
			continue
		}
		if rd.kind == "video" && ps.Video.Delivery == "transcode" {
			if probs := transcodedVideoProblems(path, rd.name); probs != "" {
				t.Errorf("%s: %s", label, probs)
			}
		}
		// decode cleanly
		_, errs, err := runTool(3*time.Minute, "ffmpeg", "-v", "warning", "-i", path, "-f", "null", "-")
		if err != nil || strings.TrimSpace(errs) != "" {
			t.Errorf("%s: ffmpeg decode: %v\n%s", label, err, truncate(strings.TrimSpace(errs), 600))
		}
		ps2, err := packetsOf(path)
		if err != nil {
			t.Errorf("%s: %v", label, err)
			continue
		}
		sp := spanOf(ps2)
		rs := renditionStats{kind: rd.kind, name: rd.name, span: sp}
		// Start and end compared across renditions are presentation times
		// read from the boxes (see presentationSpan); the step, gap and
		// keyframe checks below are relative and keep ffprobe's packets.
		if ps, pe, ok := presentationSpan(init, segs); ok {
			rs.span.start, rs.span.end = ps, pe
		} else {
			t.Errorf("%s: cannot read sample times from the fragments", label)
		}
		if rd.kind == "video" {
			videoFrame = sp.step
		}
		// playlist timeline against the fragments' tfdt
		ts := timescaleOf(init)
		cum := 0.0
		var first float64
		for i, s := range rd.segs {
			if bt, ok := baseDecodeTime(segs[i], ts); ok {
				if i == 0 {
					first = bt
				}
				if d := math.Abs((bt - first) - cum); d > rs.tfdtMax {
					rs.tfdtMax = d
				}
			}
			cum += s.dur
		}
		if rs.tfdtMax > max(0.05, 2*sp.step) {
			t.Errorf("%s: fragment start times drift from the playlist's EXTINF sum by up to %.3fs", label, rs.tfdtMax)
		}
		if sp.maxGap > max(0.05, 1.5*sp.step) {
			t.Errorf("%s: timestamp gap of %.3fs beyond the normal step %.3fs", label, sp.maxGap, sp.step)
		}
		// every segment boundary sits on a video keyframe
		if rd.kind == "video" {
			cum = 0
			for i, s := range rd.segs {
				if i > 0 {
					ok := false
					for _, p := range ps2 {
						if p.key && math.Abs(p.pts-(sp.start+cum)) < max(0.05, sp.step) {
							ok = true
							break
						}
					}
					if !ok {
						t.Errorf("%s: segment %d starts at %.3fs, which is no keyframe", label, i, sp.start+cum)
						break
					}
				}
				cum += s.dur
			}
		}
		stats = append(stats, rs)
	}
	// audio and video agree
	var vid *renditionStats
	for i := range stats {
		if stats[i].kind == "video" {
			vid = &stats[i]
		}
	}
	if vid == nil {
		t.Errorf("%s: no video rendition", name)
		return stats
	}
	tol := max(videoFrame, 0.034) + 0.002
	dv := vid.span.end - vid.span.start
	if itemDur > 0 && math.Abs(dv-itemDur) > tol {
		t.Errorf("%s: video rendition lasts %.3fs, the item %.3fs (tolerance %.3fs)", name, dv, itemDur, tol)
	}
	if ps.DurationMS > 0 && math.Abs(dv-float64(ps.DurationMS)/1000) > tol {
		t.Errorf("%s: video rendition lasts %.3fs, session duration_ms %d", name, dv, ps.DurationMS)
	}
	for _, r := range stats {
		if r.kind != "audio" {
			continue
		}
		da := r.span.end - r.span.start
		if math.Abs(da-dv) > tol {
			t.Errorf("%s: audio rendition %q lasts %.3fs (start %.3f end %.3f), video %.3fs (start %.3f end %.3f), tolerance %.3fs", name, r.name, da, r.span.start, r.span.end, dv, vid.span.start, vid.span.end, tol)
		}
		if math.Abs(r.span.start-vid.span.start) > tol || math.Abs(r.span.end-vid.span.end) > tol {
			t.Errorf("%s: audio rendition %q spans %.3f-%.3f, video %.3f-%.3f", name, r.name, r.span.start, r.span.end, vid.span.start, vid.span.end)
		}
	}
	return stats
}

// transcodedVideoProblems checks a downloaded transcoded rendition: H.264
// at the size its RESOLUTION advertises.
func transcodedVideoProblems(path, resolution string) string {
	out, errs, err := runTool(time.Minute, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", path)
	if err != nil {
		return fmt.Sprintf("ffprobe: %v %s", err, errs)
	}
	f := strings.Split(strings.TrimSpace(out), ",")
	if len(f) != 3 || f[0] != "h264" || f[1]+"x"+f[2] != resolution {
		return fmt.Sprintf("transcoded video is %q, want h264 at %s", strings.TrimSpace(out), resolution)
	}
	return ""
}

// xSeek fetches a fresh session's segments out of order (last, first,
// middle, then everything) and compares with the in-order download. A
// transcoded rendition is encoded again for each run, so its bytes and
// pixels may differ between fetches; its frames' times and keyframes must
// not.
func (st *stack) xSeek(t *testing.T, name string, ps playSessionJSON, inOrderDir, dir string) {
	transcoded := ps.Video.Delivery == "transcode"
	mi, err := st.walkMaster(ps.URL)
	if err != nil {
		t.Errorf("%s (seek): %v", name, err)
		return
	}
	n := 0
	for _, rd := range mi.rends {
		if rd.kind == "subtitles" {
			continue
		}
		label := fmt.Sprintf("%s (seek): %s %s", name, rd.kind, rd.name)
		init := st.fetchSigned("GET", rd.mapPath)
		if init.status != 200 {
			t.Errorf("%s: init %d", label, init.status)
			continue
		}
		got := make([][]byte, len(rd.segs))
		order := []int{len(rd.segs) - 1, 0, len(rd.segs) / 2}
		for _, i := range order {
			f := st.fetchSigned("GET", rd.segs[i].uri)
			if f.status != 200 {
				t.Errorf("%s: segment %d: %d %v", label, i, f.status, f.err)
				got = nil
				break
			}
			if got[i] == nil {
				got[i] = f.body
			}
		}
		if got == nil {
			continue
		}
		for i, s := range rd.segs {
			f := st.fetchSigned("GET", s.uri)
			if f.status != 200 {
				t.Errorf("%s: segment %d on the sequential pass: %d", label, i, f.status)
				got = nil
				break
			}
			if got[i] == nil {
				got[i] = f.body
			} else if !bytes.Equal(got[i], f.body) && !(transcoded && rd.kind == "video") {
				t.Errorf("%s: segment %d differs between two fetches in the same session (%d vs %d bytes)", label, i, len(got[i]), len(f.body))
			}
		}
		if got == nil {
			continue
		}
		buf := append([]byte(nil), init.body...)
		for _, b := range got {
			buf = append(buf, b...)
		}
		oooPath := filepath.Join(dir, fmt.Sprintf("%s-%d.mp4", rd.kind, n))
		os.WriteFile(oooPath, buf, 0o644)
		ref, err := os.ReadFile(filepath.Join(inOrderDir, fmt.Sprintf("%s-%d.mp4", rd.kind, n)))
		n++
		if err != nil {
			continue
		}
		if bytes.Equal(ref, buf) {
			continue
		}
		if transcoded && rd.kind == "video" {
			if probs := sameFrameTimes(filepath.Join(inOrderDir, fmt.Sprintf("%s-%d.mp4", rd.kind, n-1)), oooPath); probs != "" {
				t.Errorf("%s: out-of-order fetch of a transcode: %s", label, probs)
			}
			continue
		}
		a, err1 := framemd5(filepath.Join(inOrderDir, fmt.Sprintf("%s-%d.mp4", rd.kind, n-1)))
		b, err2 := framemd5(oooPath)
		switch {
		case err1 != nil || err2 != nil:
			t.Errorf("%s: framemd5: %v / %v", label, err1, err2)
		case a != b:
			t.Errorf("%s: out-of-order fetch decodes to different frames than the in-order fetch: %s vs %s", label, b, a)
		default:
			t.Logf("%s: bytes differ (%d vs %d) but the frames are identical (%s)", label, len(buf), len(ref), a)
		}
	}
}

// sameFrameTimes compares the packets of two downloads of one transcoded
// rendition: the same number of frames at the same times. (Where the
// encoder put keyframes between the planned segment starts may differ.)
func sameFrameTimes(a, b string) string {
	pa, err1 := packetsOf(a)
	pb, err2 := packetsOf(b)
	if err1 != nil || err2 != nil {
		return fmt.Sprintf("%v / %v", err1, err2)
	}
	if len(pa) != len(pb) {
		return fmt.Sprintf("%d frames, in order %d", len(pb), len(pa))
	}
	for i := range pa {
		if math.Abs(pa[i].pts-pb[i].pts) > 0.001 {
			return fmt.Sprintf("frame %d at %.3fs, in order at %.3fs", i, pb[i].pts, pa[i].pts)
		}
	}
	return ""
}

// xSubtitles: every WebVTT of the session parses.
func (st *stack) xSubtitles(t *testing.T, name string, ps playSessionJSON, durS float64) {
	if durS <= 0 {
		durS = float64(ps.DurationMS) / 1000
	}
	for _, s := range ps.SubtitleTracks {
		if !s.Deliverable {
			continue
		}
		f := st.fetchSigned("GET", s.URL)
		if f.err != nil || f.status != 200 {
			t.Errorf("%s: subtitle %s: %v %d", name, s.Key, f.err, f.status)
			continue
		}
		if ct := f.hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/vtt") {
			t.Errorf("%s: subtitle %s Content-Type %q", name, s.Key, ct)
		}
		for _, p := range checkVTT(f.body, durS+1) {
			t.Errorf("%s: subtitle %s: %s", name, s.Key, p)
		}
	}
	if ps.Mode == "hls" {
		mi, err := st.walkMaster(ps.URL)
		if err != nil {
			return
		}
		for _, rd := range mi.rends {
			if rd.kind != "subtitles" {
				continue
			}
			for _, s := range rd.segs {
				f := st.fetchSigned("GET", s.uri)
				if f.status != 200 {
					t.Errorf("%s: subtitle playlist segment %s: %d", name, shortPath(s.uri), f.status)
					continue
				}
				for _, p := range checkVTT(f.body, durS+1) {
					t.Errorf("%s: subtitle rendition %s: %s", name, rd.name, p)
				}
			}
		}
	}
}

func (st *stack) pickItems(items []itemInfo, subs ...string) []itemInfo {
	var out []itemInfo
	for _, s := range subs {
		for _, it := range items {
			if strings.Contains(it.Title, s) {
				out = append(out, it)
				break
			}
		}
	}
	return out
}

// xCleanupMidPlay starts several sessions, pulls segments from the middle
// (so that ffmpeg is running), stops them, and wants the worker idle.
func (st *stack) xCleanupMidPlay(t *testing.T, items []itemInfo) {
	picks := st.pickItems(items, "Film", "Surround Sound", "Long Movie")
	profs := []string{"a", "b", "c"}
	var sessions []playSessionJSON
	for i, it := range picks {
		if i >= len(profs) {
			break
		}
		res := st.tryPlay(profs[i], it.ID, "limited", "hls")
		if res.code != "" {
			t.Logf("mid-play: %s: %s", it.Title, res.err)
			continue
		}
		mi, err := st.walkMaster(res.ps.URL)
		if err != nil {
			t.Errorf("mid-play %s: %v", it.Title, err)
			continue
		}
		for _, rd := range mi.rends {
			if rd.kind == "subtitles" || len(rd.segs) == 0 {
				continue
			}
			st.fetchSigned("GET", rd.mapPath)
			st.fetchSigned("GET", rd.segs[len(rd.segs)/2].uri)
		}
		sessions = append(sessions, res.ps)
		t.Logf("mid-play: %s: %d worker descendants while playing", it.Title, len(descendantsOf(st.worker.cmd.Process.Pid)))
	}
	for i, ps := range sessions {
		st.mustCtl(profs[i], "stop", ps.ID)
	}
	d, procs, files := st.waitIdle(90 * time.Second)
	t.Logf("mid-play: worker idle %s after stop", d.Round(time.Second))
	if len(procs) > 0 || len(files) > 0 {
		t.Errorf("after stopping mid-play sessions, 90 s later: processes %v, scratch %v", procs, files)
	}
}

// xAbandoned: a session that is never stopped must not keep ffmpeg alive for
// ever. The worker removes idle jobs after 60 s.
func (st *stack) xAbandoned(t *testing.T, items []itemInfo) {
	picks := st.pickItems(items, "Long Movie", "Film")
	if len(picks) == 0 {
		t.Skip("no item")
	}
	res := st.tryPlay("d", picks[0].ID, "limited", "hls")
	if res.code != "" {
		t.Skip(res.err)
	}
	mi, err := st.walkMaster(res.ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, rd := range mi.rends {
		if rd.kind != "subtitles" && len(rd.segs) > 0 {
			st.fetchSigned("GET", rd.mapPath)
			st.fetchSigned("GET", rd.segs[0].uri)
		}
	}
	t.Logf("abandoned: %d worker descendants right after the fetches", len(descendantsOf(st.worker.cmd.Process.Pid)))
	d, procs, files := st.waitIdle(120 * time.Second)
	t.Logf("abandoned (not stopped): worker idle after %s", d.Round(time.Second))
	if len(procs) > 0 || len(files) > 0 {
		t.Errorf("an abandoned session left processes %v and scratch %v after 120 s", procs, files)
	}
	st.mustCtl("d", "stop", res.ps.ID)
}

// xAVFoundation runs the AVFoundation checker on one session per kind.
// avcheckBin builds test/e2e/avcheck (or takes $AVCHECK); "" and the
// reason where AVFoundation is not available.
func avcheckBin(t *testing.T) (string, string) {
	if runtime.GOOS != "darwin" {
		return "", "AVFoundation needs macOS"
	}
	if bin := os.Getenv("AVCHECK"); bin != "" {
		return bin, ""
	}
	src, _ := filepath.Abs(filepath.Join("avcheck", "avcheck.swift"))
	bin := filepath.Join(t.TempDir(), "avcheck")
	out, errs, err := runTool(10*time.Minute, "swiftc", "-O", src, "-o", bin)
	if err != nil {
		return "", fmt.Sprintf("cannot build avcheck: %v\n%s%s", err, out, errs)
	}
	return bin, ""
}

// xLosslessAudio plays every version whose audio is TrueHD, MLP, DTS or
// PCM (the fixture library groups the audio codec clips into one item's
// versions, of which the matrix plays only the first) on each profile:
// FLAC where the profile lists flac, E-AC-3 or AAC elsewhere. FLAC
// sessions are downloaded and decoded like any HLS session, and played by
// AVFoundation.
func (st *stack) xLosslessAudio(t *testing.T, items []itemInfo, work string) {
	bin, why := avcheckBin(t)
	played := 0
	for idx, it := range items {
		for vi, v := range it.versionList {
			lossless := false
			for _, a := range v.Audio {
				lossless = lossless || losslessAudio(a.Codec)
			}
			if v.Missing || !lossless {
				continue
			}
			for _, prof := range devProfiles {
				name := fmt.Sprintf("%s version %d (%s) %s", it.Title, vi, v.Name, prof)
				res := st.tryPlay("a", it.ID, prof, "auto", "--media-file", v.ID)
				if res.code != "" {
					if res.code == "error" {
						t.Errorf("%s: play: %s", name, res.err)
					}
					continue
				}
				ps := res.ps
				checkLosslessAudio(t, name, v, prof, ps)
				if ps.Mode == "hls" {
					flac := false
					for _, a := range ps.AudioTracks {
						flac = flac || a.Delivery == "flac"
					}
					if flac {
						played++
						dir := filepath.Join(work, fmt.Sprintf("lossless-%d-%d-%s", idx, vi, prof))
						os.MkdirAll(dir, 0o755)
						st.xHLS(t, name, ps, float64(v.Duration)/1000, dir, nil)
						os.RemoveAll(dir)
						if bin != "" {
							out, errs, err := runTool(3*time.Minute, bin, st.base+ps.URL)
							t.Logf("AV %s:\n%s%s", name, out, errs)
							if err != nil || strings.Contains(out, "AVCHECK-FAIL") {
								t.Errorf("AVFoundation rejected %s: %v", name, err)
							}
						}
					}
				}
				st.mustCtl("a", "stop", ps.ID)
			}
		}
	}
	t.Logf("%d FLAC sessions played", played)
	if why != "" {
		t.Logf("AVFoundation not checked: %s", why)
	}
	if played == 0 {
		t.Skip("the fixture library has no TrueHD, MLP, DTS or PCM audio (this ffmpeg cannot encode it)")
	}
}

func (st *stack) xAVFoundation(t *testing.T, items []itemInfo) {
	bin, why := avcheckBin(t)
	if bin == "" {
		t.Skip(why)
	}
	type pick struct {
		title, prof, prefer, why string
		more                     []string
	}
	// Every distinct item once (appletv-4k, else mac), plus the cases that
	// need a particular profile: audio conversion, forced HLS and
	// transcoding (codec, size and bit rate).
	picks := []pick{
		{"Surround Sound", "limited", "auto", "multi-audio with audio conversion", nil},
		{"Big Buck Bunny", "iphone", "hls", "forced-hls mp4", nil},
		{"HEVC Direct", "h264-1080", "auto", "transcode hevc to h264", nil},
	}
	for _, tc := range transcodeCases(items) {
		picks = append(picks, pick{"\x00" + tc.item.ID, tc.prof, "auto", "transcode " + tc.what, tc.more})
	}
	for _, it := range items {
		picks = append(picks, pick{"\x00" + it.ID, "appletv-4k", "auto", it.Title, nil}, pick{"\x00" + it.ID, "mac", "auto", it.Title + " (mac)", nil})
	}
	skipMac := map[string]bool{}
	for _, p := range picks {
		if strings.HasSuffix(p.why, "(mac)") && skipMac[strings.TrimSuffix(p.why, " (mac)")] {
			continue
		}
		var it *itemInfo
		for i := range items {
			if strings.Contains(items[i].Title, p.title) || p.title == "\x00"+items[i].ID {
				it = &items[i]
				break
			}
		}
		if it == nil {
			t.Logf("AV %-34s: no such item", p.why)
			continue
		}
		res := st.tryPlay("a", it.ID, p.prof, p.prefer, p.more...)
		if res.code != "" {
			t.Logf("AV %-34s %s/%s: %s", p.why, p.prof, p.prefer, res.code)
			continue
		}
		if strings.HasPrefix(p.why, "transcode") && res.ps.Video.Delivery != "transcode" {
			t.Errorf("AV %s (%s, %s): delivery %q, want transcode", p.why, it.Title, p.prof, res.ps.Video.Delivery)
		}
		skipMac[p.why] = true
		out, errs, err := runTool(3*time.Minute, bin, st.base+res.ps.URL)
		t.Logf("AV %s (%s, profile %s, mode %s):\n%s%s", p.why, it.Title, p.prof, res.ps.Mode, out, errs)
		if err != nil || strings.Contains(out, "AVCHECK-FAIL") {
			t.Errorf("AVFoundation rejected %s (%s, %s, %s): %v", p.why, it.Title, p.prof, res.ps.Mode, err)
		}
		st.mustCtl("a", "stop", res.ps.ID)
	}
}

// transcodeCase is a version of an item that a profile must get as a
// transcode.
type transcodeCase struct {
	item  itemInfo
	what  string
	prof  string
	more  []string // further play arguments (--media-file, limits)
	check func(t *testing.T, name string, ps playSessionJSON)
}

// transcodeCases finds, among the scanned versions, AV1 and high-bit-rate
// HEVC (the Codecs library) and builds the transcode rows: both for the
// Safari-like profile (H.264 only, 1080p), the HEVC also for a profile
// that plays HEVC but caps the bit rate, once above the top rung's rate
// (1080p stays) and once below it (1080p goes).
func transcodeCases(items []itemInfo) []transcodeCase {
	var out []transcodeCase
	var haveAV1, haveHBR bool
	for _, it := range items {
		for _, v := range it.versionList {
			if v.Missing || len(v.Video) == 0 {
				continue
			}
			vs := v.Video[0]
			file := []string{"--media-file", v.ID}
			switch {
			case vs.Codec == "av1" && !haveAV1:
				haveAV1 = true
				out = append(out, transcodeCase{it, "av1", "h264-1080", file, wantSource("av1", 0)})
			case vs.Codec == "hevc" && vs.BitRate > 12_000_000 && vs.Height >= 1080 && !haveHBR:
				haveHBR = true
				out = append(out,
					transcodeCase{it, "high-bit-rate hevc", "h264-1080", file, wantSource("hevc", 1080)},
					transcodeCase{it, "hevc over a 10 Mb/s cap", "appletv-4k", append(slices.Clone(file), "--max-video-bit-rate", "10000000"), wantSource("hevc", 1080)},
					transcodeCase{it, "hevc over a 6 Mb/s cap", "appletv-4k", append(slices.Clone(file), "--max-video-bit-rate", "6000000"), wantSource("hevc", 720)})
			}
		}
	}
	return out
}

// wantSource checks a transcode of a source codec; top, when set, is the
// height of the top rung (the shorter side of a landscape picture).
func wantSource(codec string, top int) func(t *testing.T, name string, ps playSessionJSON) {
	return func(t *testing.T, name string, ps playSessionJSON) {
		v := ps.Video
		if ps.Mode != "hls" || v.Delivery != "transcode" || v.Codec != "h264" || v.SourceCodec != codec || len(v.Variants) == 0 {
			t.Errorf("%s: mode %s, video %s from %s, delivery %s, variants %s", name, ps.Mode, v.Codec, v.SourceCodec, v.Delivery, ps.variantNames())
			return
		}
		if top > 0 && v.Variants[0].Height != top {
			t.Errorf("%s: top variant %dx%d, want %d lines (%s)", name, v.Variants[0].Width, v.Variants[0].Height, top, ps.variantNames())
		}
		for i, r := range v.Variants {
			if r.Name != fmt.Sprintf("v%d", i) || !strings.HasPrefix(r.Codecs, "avc1.6400") || r.MaxBitRate < r.BitRate {
				t.Errorf("%s: variant %+v", name, r)
			}
		}
	}
}

// xTranscode plays the transcode rows: each downloaded and decoded like any
// HLS session (every variant H.264 at its advertised size, segments on
// keyframes, the timeline matching the playlists), then a fresh session
// fetched out of order (a seek) giving the same frame times.
func (st *stack) xTranscode(t *testing.T, items []itemInfo, work string) {
	cases := transcodeCases(items)
	if len(cases) == 0 {
		t.Fatal("no AV1 or high-bit-rate HEVC among the scanned versions (the Codecs fixtures)")
	}
	for i, tc := range cases {
		name := fmt.Sprintf("%s (%s, %s)", tc.what, tc.item.Title, tc.prof)
		res := st.tryPlay("a", tc.item.ID, tc.prof, "auto", tc.more...)
		if res.code != "" {
			t.Errorf("%s: %s %s", name, res.code, res.err)
			continue
		}
		tc.check(t, name, res.ps)
		if p := encoderProblem(res.ps); p != "" {
			t.Errorf("%s: %s", name, p)
		}
		t.Logf("%s: variants %s", name, res.ps.variantNames())
		dir := filepath.Join(work, fmt.Sprintf("transcode-%d", i))
		os.MkdirAll(dir, 0o755)
		st.xHLS(t, name, res.ps, float64(res.ps.DurationMS)/1000, dir, nil)
		st.mustCtl("a", "stop", res.ps.ID)
		res2 := st.tryPlay("a", tc.item.ID, tc.prof, "auto", tc.more...)
		if res2.code == "" {
			dir2 := dir + "-seek"
			os.MkdirAll(dir2, 0o755)
			st.xSeek(t, name, res2.ps, dir, dir2)
			st.mustCtl("a", "stop", res2.ps.ID)
		} else {
			t.Errorf("%s: second session: %s %s", name, res2.code, res2.err)
		}
		os.RemoveAll(dir)
		os.RemoveAll(dir + "-seek")
	}
	// A minute after the last stop, no ffmpeg under the worker.
	deadline := time.Now().Add(time.Minute)
	for {
		var left []string
		for _, p := range descendantsOf(st.worker.cmd.Process.Pid) {
			if strings.Contains(p, "ffmpeg") {
				left = append(left, p)
			}
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("ffmpeg still running under the worker a minute after the last stop: %v", left)
			break
		}
		time.Sleep(time.Second)
	}
}
