package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

func init() {
	registerFlow("playback", "play every playable item with every device profile and fetch what the server hands out", checkPlayback)
	registerFlow("progress", "progress on this device shows up in a second device's events, continue watching and next up (--peer PROFILE)", checkProgress)
}

// note prints a line that is neither a pass nor a failure.
func (k *checker) note(format string, a ...any) {
	fmt.Fprintf(k.env.Stdout, "NOTE %s\n", fmt.Sprintf(format, a...))
}

// playableKinds are the item kinds that have media.
var playableKinds = []apigen.ItemKind{apigen.Movie, apigen.Episode, apigen.Video, apigen.Extra}

// playableItems lists the visible items that have a present version, with
// their details, up to max (0: all).
func (k *checker) playableItems(max int) ([]*apigen.ItemDetail, error) {
	libs, err := collect[apigen.Library](func(cur *string) (any, error) {
		return k.cl.ListLibrariesWithResponse(k.ctx, &apigen.ListLibrariesParams{Cursor: cur})
	})
	if err != nil {
		return nil, fmt.Errorf("libraries: %w", err)
	}
	var out []*apigen.ItemDetail
	for _, lib := range libs {
		kinds := playableKinds
		items, _, err := k.listItems(apigen.ListItemsParams{LibraryID: &lib.ID, Kind: &kinds, Limit: ptr(int32(200))})
		if err != nil {
			return nil, fmt.Errorf("library %q: %w", lib.Name, err)
		}
		for _, it := range items {
			if max > 0 && len(out) >= max {
				return out, nil
			}
			d, err := k.detail(it.ID)
			if err != nil {
				return nil, fmt.Errorf("item %s: %w", it.ID, err)
			}
			if len(d.Versions) > 0 && !d.Versions[0].Missing {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

func checkPlayback(k *checker, args []string) error {
	fs := k.flags("check playback")
	profs := fs.String("profiles", strings.Join(profileNames(), ","), "comma-separated device profiles")
	maxItems := fs.Int("max", 0, "most items to play (0: all)")
	probe := fs.Bool("probe", true, "run ffprobe, when it is on PATH, on the downloaded init and media segments of each rendition")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	var names []string
	for _, n := range strings.Split(*profs, ",") {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		if _, ok := deviceProfiles[n]; !ok {
			return usagef("unknown device profile %q (%s)", n, strings.Join(profileNames(), ", "))
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return usagef("--profiles is empty")
	}
	ffprobe := ""
	if *probe {
		if p, err := exec.LookPath("ffprobe"); err == nil {
			ffprobe = p
		} else {
			k.note("ffprobe not found on PATH: segments are not probed")
		}
	}
	items, err := k.playableItems(*maxItems)
	if err != nil {
		k.fail("%v", err)
		return nil
	}
	if len(items) == 0 {
		k.fail("no playable items visible")
		return nil
	}
	k.pass("playable items: %d", len(items))
	for _, d := range items {
		forcedHLS := false
		for _, prof := range names {
			mode := k.playOnce(d, prof, apigen.PlaybackPreferenceAuto, ffprobe)
			if mode == apigen.PlaybackModeDirect && !forcedHLS {
				// HLS packaging of files that would play directly is tested
				// once per item.
				forcedHLS = true
				k.playOnce(d, prof, apigen.PlaybackPreferenceHls, ffprobe)
			}
		}
	}
	return nil
}

// playOnce creates a play session, verifies everything it hands out, stops
// it and checks that its URLs then stop working. It returns the mode, or ""
// when no session was made.
func (k *checker) playOnce(d *apigen.ItemDetail, prof string, prefer apigen.PlaybackPreference, ffprobe string) apigen.PlaybackMode {
	name := fmt.Sprintf("item %s %q profile %s", d.ID, d.Title, prof)
	if prefer != apigen.PlaybackPreferenceAuto {
		name += " prefer " + string(prefer)
	}
	caps, _ := capabilities(prof)
	req := apigen.PlaySessionRequest{ItemID: d.ID, Capabilities: caps, Prefer: &prefer}
	r, err := k.cl.CreatePlaySessionWithResponse(k.ctx, nil, req)
	if err == nil && r.JSON201 != nil {
		r, err = replaceGoneGPU(k.cmdCtx, k.cl, req, r, func(s string) { k.note("%s: %s", name, s) })
	}
	if err := check(r, err); err != nil {
		var pe *ProblemError
		if errors.As(err, &pe) && pe.Status == http.StatusUnprocessableEntity && pe.Problem.Code == "playback_unsupported" {
			v := d.Versions[0].VideoStreams
			if len(v) > 0 && obviouslyPlayable(caps, v[0]) && prefer != apigen.PlaybackPreferenceDirect {
				k.fail("%s: playback_unsupported for %s %dx%d that the profile plays", name, v[0].Codec, v[0].Width, v[0].Height)
			} else {
				k.pass("%s: playback_unsupported", name)
			}
			return ""
		}
		k.fail("%s: create: %v", name, err)
		return ""
	}
	ps := r.JSON201
	ok := k.verifySession(name, d, ps, prefer)
	m, u, err := newMediaFetcher(k.cmdCtx, k.sess.base, ps.URL)
	if err != nil {
		k.fail("%s: %v", name, err)
		k.stopSession(name, ps.ID)
		return ps.Mode
	}
	switch ps.Mode {
	case apigen.PlaybackModeDirect:
		ok = k.checkDirect(name, m, u) && ok
	case apigen.PlaybackModeHls:
		ok = k.checkHLS(name, m, u, ps, ffprobe) && ok
	}
	ok = k.checkSubtitles(name, m, u, ps) && ok
	ok = k.checkTampered(name, m, u) && ok
	ok = k.checkGet(name, ps) && ok
	if !k.stopSession(name, ps.ID) {
		return ps.Mode
	}
	ok = k.checkEnded(name, ps.ID) && ok
	if resp, _, err := m.get("GET", u, nil, maxPlaylistBody); err != nil || resp.StatusCode != http.StatusNotFound {
		k.fail("%s: URL still served after stop (%v)", name, statusOf(resp, err))
		ok = false
	}
	if ok {
		k.pass("%s: %s", name, ps.Mode)
	}
	return ps.Mode
}

func statusOf(resp *http.Response, err error) any {
	if err != nil {
		return err
	}
	return resp.StatusCode
}

func (k *checker) stopSession(name, id string) bool {
	r, err := k.cl.StopPlaySessionWithResponse(k.ctx, id, apigen.StopPlaybackRequest{})
	if err := check(r, err); err != nil {
		k.fail("%s: stop: %v", name, err)
		return false
	}
	return true
}

// verifySession checks the session's own fields.
func (k *checker) verifySession(name string, d *apigen.ItemDetail, ps *apigen.PlaySession, prefer apigen.PlaybackPreference) bool {
	var probs []string
	if ps.ItemID != d.ID {
		probs = append(probs, "item_id "+ps.ItemID)
	}
	url := str(ps.URL)
	if !uuidRE.MatchString(ps.ID) || !strings.HasPrefix(url, playPrefix+ps.ID+"/") {
		probs = append(probs, fmt.Sprintf("url %q is not below %s%s/", truncateText(redactPlayPath(url), 60), playPrefix, ps.ID))
	}
	if ps.State != apigen.PlaybackStatePlaying || ps.EndedAt != nil {
		probs = append(probs, fmt.Sprintf("a new session in state %s", ps.State))
	}
	if ps.DeviceID != k.sess.prof.DeviceID {
		probs = append(probs, "device_id "+ps.DeviceID+" is not this device")
	}
	if ps.PartCount < 1 || ps.PartIndex < 0 || ps.PartIndex >= ps.PartCount || (ps.NextMediaFileID != nil) != (ps.PartIndex+1 < ps.PartCount) {
		probs = append(probs, fmt.Sprintf("part %d of %d, next_media_file_id set=%v", ps.PartIndex, ps.PartCount, ps.NextMediaFileID != nil))
	}
	probs = append(probs, videoDeliveryProblems(ps)...)
	if prefer == apigen.PlaybackPreferenceHls && ps.Mode != apigen.PlaybackModeHls {
		probs = append(probs, "prefer hls gave mode "+string(ps.Mode))
	}
	if prefer == apigen.PlaybackPreferenceDirect && ps.Mode != apigen.PlaybackModeDirect {
		probs = append(probs, "prefer direct gave mode "+string(ps.Mode))
	}
	if ps.Mode == apigen.PlaybackModeDirect {
		if c := sessionContainer(d, ps.MediaFileID); c != "" && c != "mp4" && c != "mov" && c != "m4v" {
			probs = append(probs, fmt.Sprintf("mode direct for a %s file (direct play is for mp4 and mov)", c))
		}
	}
	if ps.Mode == apigen.PlaybackModeDirect && !strings.HasSuffix(url, "/file") || ps.Mode == apigen.PlaybackModeHls && !strings.HasSuffix(url, "/hls/master.m3u8") {
		probs = append(probs, fmt.Sprintf("mode %s with url ending %q", ps.Mode, url[max(strings.LastIndexByte(url, '/'), 0):]))
	}
	switch {
	case ps.ExpiresAt == nil:
		probs = append(probs, "no expires_at")
	case *ps.ExpiresAt-ps.CreatedAt < 23*time.Hour.Milliseconds() || *ps.ExpiresAt-ps.CreatedAt > 24*time.Hour.Milliseconds():
		// Signed once, for the session's whole 24-hour life.
		probs = append(probs, fmt.Sprintf("expires_at %s is not 24 hours after created_at %s", ms(*ps.ExpiresAt), ms(ps.CreatedAt)))
	}
	if ps.DurationMs <= 0 {
		probs = append(probs, "duration_ms not positive")
	}
	if str(ps.NextItemID) != str(d.NextEpisodeID) {
		probs = append(probs, fmt.Sprintf("next_item_id %q, the item's next episode %q", str(ps.NextItemID), str(d.NextEpisodeID)))
	}
	selected := 0
	for _, a := range ps.AudioTracks {
		if a.Selected {
			selected++
		}
	}
	if len(ps.AudioTracks) > 0 && selected != 1 {
		probs = append(probs, fmt.Sprintf("%d selected audio tracks", selected))
	}
	for _, s := range ps.SubtitleTracks {
		if s.Deliverable != (s.URL != nil) {
			probs = append(probs, fmt.Sprintf("subtitle %s deliverable=%v but url set=%v", s.Key, s.Deliverable, s.URL != nil))
		}
	}
	if len(probs) > 0 {
		k.fail("%s: session: %s", name, strings.Join(probs, "; "))
		return false
	}
	return true
}

// sessionContainer is the container of the session's media file as the
// item's detail reports it, or "" when the detail does not say.
func sessionContainer(d *apigen.ItemDetail, fileID string) string {
	lower := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.ToLower(*p)
	}
	for _, v := range d.Versions {
		for _, p := range v.Parts {
			if p.ID == fileID && p.Container != nil {
				return lower(p.Container)
			}
		}
		if v.ID == fileID || slices.ContainsFunc(v.Parts, func(p apigen.MediaPart) bool { return p.ID == fileID }) {
			return lower(v.Container)
		}
	}
	// A media file the detail does not list: the session played the
	// default, which is the first version.
	if len(d.Versions) > 0 {
		return lower(d.Versions[0].Container)
	}
	return ""
}

// checkDirect checks HEAD and byte ranges at the start, middle and end.
func (k *checker) checkDirect(name string, m *mediaFetcher, u string) bool {
	resp, _, err := m.get("HEAD", u, nil, 0)
	if err != nil || resp.StatusCode != http.StatusOK {
		k.fail("%s: HEAD file: %v", name, statusOf(resp, err))
		return false
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	ct := resp.Header.Get("Content-Type")
	switch {
	case err != nil || size <= 0:
		k.fail("%s: HEAD file: Content-Length %q", name, resp.Header.Get("Content-Length"))
		return false
	case ct != "video/mp4" && ct != "video/quicktime":
		k.fail("%s: file Content-Type %q", name, ct)
		return false
	case resp.Header.Get("Accept-Ranges") != "bytes":
		k.fail("%s: file without Accept-Ranges: bytes", name)
		return false
	}
	if probs := signedHeaderProblems(resp.Header, resFile); len(probs) > 0 {
		k.fail("%s: file: %s", name, strings.Join(probs, "; "))
		return false
	}
	const n = 1024
	for _, start := range []int64{0, size / 2, max(0, size-n)} {
		end := min(start+n, size) - 1
		resp, b, err := m.get("GET", u, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", start, end)}, n)
		want := fmt.Sprintf("bytes %d-%d/%d", start, end, size)
		if err != nil || resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != want || int64(len(b)) != end-start+1 {
			k.fail("%s: Range %d-%d: %v, Content-Range %q, %d bytes", name, start, end, statusOf(resp, err), headerOf(resp, "Content-Range"), len(b))
			return false
		}
		if start == 0 && boxType(b) != "ftyp" {
			k.fail("%s: the file does not start with an ftyp box", name)
			return false
		}
	}
	if resp, _, err := m.get("GET", u, map[string]string{"Range": fmt.Sprintf("bytes=%d-", size)}, 1<<16); err != nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		k.fail("%s: Range past the end: %v, want 416", name, statusOf(resp, err))
		return false
	}
	return true
}

// videoDeliveryProblems checks the session's video: a copy has no variants
// and reports its source as delivered; a transcode is H.264 in HLS on a
// ladder v0, v1, ... of even sizes, highest first, whose top rung is the
// video's own size.
func videoDeliveryProblems(ps *apigen.PlaySession) []string {
	v := ps.Video
	var probs []string
	switch v.Delivery {
	case apigen.VideoDeliveryCopy:
		if len(v.Variants) != 0 {
			probs = append(probs, fmt.Sprintf("copied video with %d variants", len(v.Variants)))
		}
		if v.Encoder != nil {
			probs = append(probs, fmt.Sprintf("copied video with encoder %s", *v.Encoder))
		}
		if v.SourceCodec != string(v.Codec) || v.SourceWidth != v.Width || v.SourceHeight != v.Height {
			probs = append(probs, fmt.Sprintf("copied video %s %dx%d from source %s %dx%d", v.Codec, v.Width, v.Height, v.SourceCodec, v.SourceWidth, v.SourceHeight))
		}
	case apigen.VideoDeliveryTranscode:
		if ps.Mode != apigen.PlaybackModeHls {
			probs = append(probs, "transcoded video in mode "+string(ps.Mode))
		}
		if v.Codec != apigen.H264 || v.Hdr != apigen.VideoRangeSdr {
			probs = append(probs, fmt.Sprintf("transcoded video is %s %s, want h264 sdr", v.Codec, v.Hdr))
		}
		// Either encoder is right: which one depends on the worker's GPU.
		if v.Encoder == nil || !v.Encoder.Valid() {
			probs = append(probs, fmt.Sprintf("transcoded video with encoder %s", str(v.Encoder)))
		}
		if len(v.Variants) == 0 {
			probs = append(probs, "transcoded video without variants")
			break
		}
		if top := v.Variants[0]; top.Width != v.Width || top.Height != v.Height {
			probs = append(probs, fmt.Sprintf("video %dx%d is not the top variant %dx%d", v.Width, v.Height, top.Width, top.Height))
		}
		for i, r := range v.Variants {
			switch {
			case r.Name != fmt.Sprintf("v%d", i):
				probs = append(probs, fmt.Sprintf("variant %d named %q", i, r.Name))
			case r.Width < 2 || r.Height < 2 || r.Width%2 != 0 || r.Height%2 != 0:
				probs = append(probs, fmt.Sprintf("variant %s is %dx%d, not even", r.Name, r.Width, r.Height))
			case r.BitRate <= 0 || r.MaxBitRate < r.BitRate:
				probs = append(probs, fmt.Sprintf("variant %s bit rate %d, peak %d", r.Name, r.BitRate, r.MaxBitRate))
			case !avcHighRE.MatchString(r.Codecs):
				probs = append(probs, fmt.Sprintf("variant %s CODECS %q is not H.264 High", r.Name, r.Codecs))
			case i > 0 && r.Width*r.Height >= v.Variants[i-1].Width*v.Variants[i-1].Height:
				probs = append(probs, fmt.Sprintf("variant %s is not smaller than %s", r.Name, v.Variants[i-1].Name))
			}
		}
	default:
		probs = append(probs, "video delivery "+string(v.Delivery))
	}
	return probs
}

// avcHighRE matches the CODECS string of H.264 High at any level.
var avcHighRE = regexp.MustCompile(`^avc1\.6400[0-9A-F]{2}$`)

// variantOf returns the session's transcoded variant a multivariant
// playlist entry plays (its URI is <name>/media.m3u8).
func variantOf(ps *apigen.PlaySession, uri string) (apigen.VideoVariant, bool) {
	name, ok := strings.CutSuffix(uri, "/media.m3u8")
	if !ok {
		return apigen.VideoVariant{}, false
	}
	for _, v := range ps.Video.Variants {
		if v.Name == name {
			return v, true
		}
	}
	return apigen.VideoVariant{}, false
}

// variantProblems checks an #EXT-X-STREAM-INF against the brief: bandwidth,
// RFC 6381 codecs naming the session's video codec, resolution, frame rate,
// video range, and an audio group that exists. For transcoded video the
// entry must play one of the session's variants, at its size, with its
// codec string, in SDR.
func variantProblems(v hlsVariant, ps *apigen.PlaySession, audioGroups map[string]bool) []string {
	var probs []string
	wantRes := fmt.Sprintf("%dx%d", ps.Video.Width, ps.Video.Height)
	if ps.Video.Delivery == apigen.VideoDeliveryTranscode {
		tv, ok := variantOf(ps, v.URI)
		if !ok {
			return []string{fmt.Sprintf("URI %q plays none of the session's variants", truncateText(v.URI, 40))}
		}
		wantRes = fmt.Sprintf("%dx%d", tv.Width, tv.Height)
		if video, _, _ := splitCodecs(v.Attrs["CODECS"]); !slices.Equal(video["h264"], []string{tv.Codecs}) {
			probs = append(probs, fmt.Sprintf("CODECS %q does not name the variant's %s", v.Attrs["CODECS"], tv.Codecs))
		}
		if r := v.Attrs["VIDEO-RANGE"]; r != "SDR" {
			probs = append(probs, "transcoded VIDEO-RANGE "+r)
		}
	}
	for _, a := range []string{"BANDWIDTH", "CODECS", "RESOLUTION", "VIDEO-RANGE"} {
		// AVFoundation refuses a CODECS that names MPEG-4 Part 2, so
		// MediaVault leaves it out for that video.
		if a == "CODECS" && ps.Video.Codec == apigen.Mpeg4 {
			if v.Attrs[a] != "" {
				probs = append(probs, "CODECS on an MPEG-4 Part 2 variant")
			}
			continue
		}
		if v.Attrs[a] == "" {
			probs = append(probs, "no "+a)
		}
	}
	if ps.Video.FrameRate != nil && v.Attrs["FRAME-RATE"] == "" {
		probs = append(probs, "no FRAME-RATE")
	}
	if r := v.Attrs["VIDEO-RANGE"]; r != "" && r != "SDR" && r != "PQ" && r != "HLG" {
		probs = append(probs, "VIDEO-RANGE "+r)
	}
	if v.Attrs["RESOLUTION"] != "" && v.Attrs["RESOLUTION"] != wantRes {
		probs = append(probs, fmt.Sprintf("RESOLUTION %s, the session's video is %s", v.Attrs["RESOLUTION"], wantRes))
	}
	if codecs := v.Attrs["CODECS"]; codecs != "" {
		hasAudio := v.Attrs["AUDIO"] != "" || len(ps.AudioTracks) > 0
		probs = append(probs, codecsProblems(codecs, string(ps.Video.Codec), hasAudio)...)
	}
	if g := v.Attrs["AUDIO"]; g != "" && !audioGroups[g] {
		probs = append(probs, "AUDIO group "+g+" has no renditions")
	} else if g == "" && len(audioGroups) > 0 {
		probs = append(probs, "no AUDIO group although there are audio renditions")
	}
	return probs
}

// RFC 6381 codec strings of the families MediaVault's HLS can carry, by
// family. Each pattern is the whole entry.
type codecFamily struct {
	re    *regexp.Regexp
	video string // the session's video codec this family carries; "" for audio
}

var codecFamilies = []codecFamily{
	{regexp.MustCompile(`^avc1\.[0-9A-Fa-f]{6}$`), "h264"},
	{regexp.MustCompile(`^(hvc1|hev1)\.[ABC]?[0-9]{1,2}\.[0-9A-Fa-f]{1,8}\.[LH][0-9]{1,3}(\.[0-9A-Fa-f]{1,2}){0,6}$`), "hevc"},
	{regexp.MustCompile(`^dvh1\.[0-9]{2}\.[0-9]{2}$`), "hevc"},
	{regexp.MustCompile(`^av01\.[0-2]\.[0-9]{2}[MH]\.(08|10|12)(\.[0-9]+){0,5}$`), "av1"},
	{regexp.MustCompile(`^vp09\.[0-9]{2}\.[0-9]{2}\.[0-9]{2}(\.[0-9]{2}){0,5}$`), "vp9"},
	{regexp.MustCompile(`^mp4a\.(40\.[0-9]{1,2}|6[9B])$`), ""},
	{regexp.MustCompile(`^(ac-3|ec-3|alac|fLaC|Opus)$`), ""},
}

// audioCodecStrings are the CODECS entries that name delivered audio of a
// codec as the session reports it.
var audioCodecStrings = map[string][]string{
	"aac":  {"mp4a.40.2", "mp4a.40.5", "mp4a.40.29"},
	"mp3":  {"mp4a.40.34", "mp4a.6B", "mp4a.69"},
	"ac3":  {"ac-3"},
	"eac3": {"ec-3"},
	"alac": {"alac"},
	"flac": {"fLaC"},
	"opus": {"Opus"},
}

// splitCodecs classifies the entries of a CODECS attribute; bad lists
// entries that are not well-formed strings of a known family.
func splitCodecs(codecs string) (video map[string][]string, audio, bad []string) {
	video = map[string][]string{}
	for _, c := range strings.Split(codecs, ",") {
		c = strings.TrimSpace(c)
		i := slices.IndexFunc(codecFamilies, func(f codecFamily) bool { return f.re.MatchString(c) })
		switch {
		case i < 0:
			bad = append(bad, c)
		case codecFamilies[i].video != "":
			video[codecFamilies[i].video] = append(video[codecFamilies[i].video], c)
		default:
			audio = append(audio, c)
		}
	}
	return video, audio, bad
}

// codecsProblems checks a CODECS attribute: every entry a well-formed RFC
// 6381 string of a known family, one video entry of the session's video
// codec, and an audio entry when the variant has audio.
func codecsProblems(codecs, videoCodec string, hasAudio bool) []string {
	var probs []string
	video, audio, bad := splitCodecs(codecs)
	for _, b := range bad {
		probs = append(probs, fmt.Sprintf("CODECS %q: %q is not a well-formed RFC 6381 string of a known codec", codecs, truncateText(b, 40)))
	}
	n := 0
	for _, v := range video {
		n += len(v)
	}
	switch {
	case len(video[videoCodec]) == 0:
		probs = append(probs, fmt.Sprintf("CODECS %q names no %s stream", codecs, videoCodec))
	case n > 1:
		probs = append(probs, fmt.Sprintf("CODECS %q names %d video streams", codecs, n))
	}
	if hasAudio && len(audio) == 0 {
		probs = append(probs, fmt.Sprintf("CODECS %q names no audio codec although the variant has audio", codecs))
	}
	return probs
}

// audioCodecProblems checks that the audio entries of a CODECS attribute
// are exactly the delivered codecs of the audio the variant plays.
func audioCodecProblems(codecs string, delivered []string) []string {
	_, audio, _ := splitCodecs(codecs)
	var probs []string
	for _, d := range delivered {
		want, ok := audioCodecStrings[d]
		if !ok {
			probs = append(probs, fmt.Sprintf("CODECS %q: delivered audio codec %q has no HLS codec string", codecs, d))
			continue
		}
		if !slices.ContainsFunc(audio, func(a string) bool { return slices.Contains(want, a) }) {
			probs = append(probs, fmt.Sprintf("CODECS %q names no %s audio (%s)", codecs, d, strings.Join(want, " or ")))
		}
	}
	for _, a := range audio {
		if !slices.ContainsFunc(delivered, func(d string) bool { return slices.Contains(audioCodecStrings[d], a) }) {
			probs = append(probs, fmt.Sprintf("CODECS %q: audio %q is none of the delivered codecs %v", codecs, a, delivered))
		}
	}
	return probs
}

// audioGroupCodecs maps each audio group of a multivariant playlist to the
// delivered codecs of its tracks, as the session reports them. A rendition
// is matched to its track by its URI (a<stream>/media.m3u8); a group with a
// rendition that matches no track is taken to hold any of the session's
// tracks.
func audioGroupCodecs(master *hlsMaster, ps *apigen.PlaySession) map[string][]string {
	all := func() []string {
		var out []string
		for _, a := range ps.AudioTracks {
			if !slices.Contains(out, string(a.Codec)) {
				out = append(out, string(a.Codec))
			}
		}
		return out
	}
	out := map[string][]string{}
	for _, md := range master.Media {
		if md.Type != "AUDIO" {
			continue
		}
		dir, _, _ := strings.Cut(md.URI, "/")
		n, err := strconv.Atoi(strings.TrimPrefix(dir, "a"))
		i := slices.IndexFunc(ps.AudioTracks, func(a apigen.PlaybackAudioTrack) bool { return int(a.Stream) == n })
		if !strings.HasPrefix(dir, "a") || err != nil || i < 0 {
			out[md.GroupID] = all()
			continue
		}
		if c := string(ps.AudioTracks[i].Codec); !slices.Contains(out[md.GroupID], c) {
			out[md.GroupID] = append(out[md.GroupID], c)
		}
	}
	return out
}

// Kinds of signed resource, for the headers each must carry.
const (
	resFile     = iota // direct-play bytes
	resPlaylist        // an HLS playlist: never stored
	resMedia           // init and media segments, WebVTT: cached privately
)

// signedHeaderProblems checks the headers every signed response carries:
// no MIME sniffing, no Referer, no CORS, and the caching rule of its kind.
func signedHeaderProblems(h http.Header, kind int) []string {
	var probs []string
	if v := h.Get("X-Content-Type-Options"); v != "nosniff" {
		probs = append(probs, fmt.Sprintf("X-Content-Type-Options %q, want nosniff", v))
	}
	if v := h.Get("Referrer-Policy"); v != "no-referrer" {
		probs = append(probs, fmt.Sprintf("Referrer-Policy %q, want no-referrer", v))
	}
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			probs = append(probs, "CORS header "+name)
		}
	}
	cc := strings.ToLower(h.Get("Cache-Control"))
	switch kind {
	case resPlaylist:
		if !strings.Contains(cc, "private") || !strings.Contains(cc, "no-store") {
			probs = append(probs, fmt.Sprintf("Cache-Control %q, want private, no-store", cc))
		}
	case resMedia:
		if !strings.Contains(cc, "private") || !strings.Contains(cc, "max-age=") || strings.Contains(cc, "public") {
			probs = append(probs, fmt.Sprintf("Cache-Control %q, want private, max-age", cc))
		}
	}
	return probs
}

// sameTimeline reports whether two media playlists have the same segment
// count and durations (to the millisecond EXTINF carries, with rounding).
func sameTimeline(a, b *hlsMediaPlaylist) bool {
	if len(a.Segments) != len(b.Segments) {
		return false
	}
	for i := range a.Segments {
		if d := a.Segments[i].Duration - b.Segments[i].Duration; d > 0.002 || d < -0.002 {
			return false
		}
	}
	return true
}

func headerOf(resp *http.Response, h string) string {
	if resp == nil {
		return ""
	}
	return resp.Header.Get(h)
}

// checkHLS walks the multivariant playlist to every rendition and fetches
// its init segment and first, middle and last media segments.
func (k *checker) checkHLS(name string, m *mediaFetcher, u string, ps *apigen.PlaySession, ffprobe string) bool {
	resp, _, err := m.get("GET", u, nil, maxPlaylistBody)
	if err != nil || resp.StatusCode != http.StatusOK {
		k.fail("%s: master: %v", name, statusOf(resp, err))
		return false
	}
	if probs := signedHeaderProblems(resp.Header, resPlaylist); len(probs) > 0 {
		k.fail("%s: master: %s", name, strings.Join(probs, "; "))
		return false
	}
	master, rends, err := m.walkHLS(u)
	if err != nil {
		k.fail("%s: %v", name, err)
		return false
	}
	ok := true
	if master.Version != 7 {
		k.fail("%s: master version %d, want 7", name, master.Version)
		ok = false
	}
	audioGroups := map[string]bool{}
	for _, md := range master.Media {
		if md.Type == "AUDIO" {
			audioGroups[md.GroupID] = true
		}
	}
	groupCodecs := audioGroupCodecs(master, ps)
	// One variant (one per rung of transcoded video) and one audio group
	// holding every track: a player offers only the renditions of the
	// group of the variant it picked, so a second group would hide tracks.
	// Each variant's CODECS then names every distinct delivered audio codec
	// (audioCodecProblems).
	transcoded := ps.Video.Delivery == apigen.VideoDeliveryTranscode
	if want := max(len(ps.Video.Variants), 1); len(master.Variants) != want || !transcoded && len(master.Variants) != 1 {
		k.fail("%s: %d variants, want %d", name, len(master.Variants), want)
		ok = false
	} else if transcoded {
		if probs := variantOrderProblems(master, ps); len(probs) > 0 {
			k.fail("%s: %s", name, strings.Join(probs, "; "))
			ok = false
		}
	}
	if len(audioGroups) > 1 {
		k.fail("%s: %d audio groups, want one holding every track", name, len(audioGroups))
		ok = false
	}
	names := map[string]bool{}
	for _, md := range master.Media {
		if md.Type != "AUDIO" {
			continue
		}
		if names[md.Name] {
			k.fail("%s: two audio renditions named %q", name, md.Name)
			ok = false
		}
		names[md.Name] = true
	}
	for _, a := range ps.AudioTracks {
		if len(audioGroups) > 0 && !names[a.Name] {
			k.fail("%s: audio track %d's name %q is no rendition's NAME", name, a.Stream, a.Name)
			ok = false
		}
	}
	for _, v := range master.Variants {
		probs := variantProblems(v, ps, audioGroups)
		if codecs := v.Attrs["CODECS"]; codecs != "" {
			// The audio this variant plays: its group's tracks, or the
			// session's audio muxed into it when it names no group.
			delivered := groupCodecs[v.Attrs["AUDIO"]]
			if v.Attrs["AUDIO"] == "" {
				for _, a := range ps.AudioTracks {
					if a.Selected {
						delivered = append(delivered, string(a.Codec))
					}
				}
			}
			probs = append(probs, audioCodecProblems(codecs, delivered)...)
		}
		if len(probs) > 0 {
			k.fail("%s: variant %s: %s", name, v.URI, strings.Join(probs, "; "))
			ok = false
		}
	}
	counts := map[string]int{}
	for _, rd := range rends {
		counts[rd.kind]++
	}
	if counts["video"] == 0 {
		k.fail("%s: no video rendition", name)
		ok = false
	}
	if want := len(ps.AudioTracks); counts["audio"] != want && !(want == 1 && counts["audio"] == 0) {
		// A single audio track may be muxed into the variant; several must
		// each be a rendition.
		k.fail("%s: %d audio renditions for %d audio tracks", name, counts["audio"], want)
		ok = false
	}
	deliverable := 0
	for _, s := range ps.SubtitleTracks {
		if s.Deliverable {
			deliverable++
		}
	}
	if counts["subtitles"] != deliverable {
		k.fail("%s: %d subtitle renditions for %d deliverable subtitles", name, counts["subtitles"], deliverable)
		ok = false
	}
	var durs []float64
	var video *hlsMediaPlaylist
	for _, rd := range rends {
		var tv *apigen.VideoVariant
		if transcoded && rd.kind == "video" {
			if v, found := variantOf(ps, renditionDir(rd.url)+"/media.m3u8"); found {
				tv = &v
			}
		}
		ok = k.checkRendition(name, m, rd, ffprobe, tv) && ok
		if rd.kind != "subtitles" {
			durs = append(durs, rd.pl.Duration())
		}
		if rd.kind == "video" && video == nil {
			video = rd.pl
		}
	}
	// Audio renditions, and the variants of transcoded video, are cut at
	// the (first) video's segment boundaries, so a player can switch
	// without a gap.
	for _, rd := range rends {
		if rd.kind == "video" && video != nil && !sameTimeline(video, rd.pl) {
			k.fail("%s: video %s is not cut at the other variants' segment boundaries", name, m.short(rd.url))
			ok = false
		}
		if rd.kind != "audio" || video == nil {
			continue
		}
		if !sameTimeline(video, rd.pl) {
			k.fail("%s: audio %s is not cut at the video's segment boundaries (%d segments, video %d)", name, m.short(rd.url), len(rd.pl.Segments), len(video.Segments))
			ok = false
		}
	}
	// Every rendition covers the same time line.
	for _, d := range durs {
		if diff := d - durs[0]; diff > 1 || diff < -1 {
			k.fail("%s: rendition durations differ: %v", name, durs)
			ok = false
			break
		}
	}
	if len(durs) > 0 {
		if diff := durs[0]*1000 - float64(ps.DurationMs); diff > 2000 || diff < -2000 {
			k.fail("%s: playlist lasts %.1fs, the session %dms", name, durs[0], ps.DurationMs)
			ok = false
		}
	}
	return ok
}

// renditionDir is the rendition name of a media playlist URL: the path
// element before media.m3u8.
func renditionDir(u string) string {
	u = strings.TrimSuffix(u, "/media.m3u8")
	return u[strings.LastIndexByte(u, '/')+1:]
}

// variantOrderProblems checks the order of a transcoded session's variants
// in the multivariant playlist: the highest of at most 720 lines (the
// shorter side) first, then the others highest first.
func variantOrderProblems(master *hlsMaster, ps *apigen.PlaySession) []string {
	vs := ps.Video.Variants
	want := make([]string, 0, len(vs))
	first := slices.IndexFunc(vs, func(v apigen.VideoVariant) bool { return min(v.Width, v.Height) <= 720 })
	if first > 0 {
		want = append(want, vs[first].Name)
	}
	for i, v := range vs {
		if i != first || first == 0 {
			want = append(want, v.Name)
		}
	}
	got := make([]string, 0, len(master.Variants))
	for _, v := range master.Variants {
		got = append(got, strings.TrimSuffix(v.URI, "/media.m3u8"))
	}
	if !slices.Equal(got, want) {
		return []string{fmt.Sprintf("variants listed as %v, want %v", got, want)}
	}
	return nil
}

// transcodePicks are the segments `check playback` fetches of a transcoded
// variant, in this order: a late one first (the worker starts a run
// there), then the one before it (a second run, which must join the first
// without gap or overlap), the first and the last.
func transcodePicks(n int) []int {
	if n < 3 {
		return segmentPicks(n)
	}
	late := n * 2 / 3
	out := []int{late, late - 1}
	for _, i := range []int{0, n - 1} {
		if !slices.Contains(out, i) {
			out = append(out, i)
		}
	}
	return out
}

// transcodeProblems checks a transcoded variant as a player sees it: an
// H.264 sample entry at the variant's size, every fetched segment starting
// with a sync sample presented within one frame of its planned start (the
// sum of the EXTINF durations before it), and the late segment and the one
// before it, made by different worker runs, joining within a frame.
func transcodeProblems(tv apigen.VideoVariant, pl *hlsMediaPlaylist, init []byte, picks []int, segs [][]byte) []string {
	tr, err := parseInit(init)
	if err != nil {
		return []string{err.Error()}
	}
	var probs []string
	if tr.sampleEntry != "avc1" && tr.sampleEntry != "avc3" {
		probs = append(probs, fmt.Sprintf("sample entry %q is not H.264", tr.sampleEntry))
	}
	if tr.width != int(tv.Width) || tr.height != int(tv.Height) {
		probs = append(probs, fmt.Sprintf("picture %dx%d, the variant is %dx%d", tr.width, tr.height, tv.Width, tv.Height))
	}
	planned := make([]float64, len(pl.Segments)+1)
	for i, s := range pl.Segments {
		planned[i+1] = planned[i] + s.Duration
	}
	frags := map[int]mp4Fragment{}
	for j, i := range picks {
		f, err := tr.parseFragment(segs[j])
		if err != nil {
			probs = append(probs, fmt.Sprintf("segment %d: %v", i, err))
			continue
		}
		frags[i] = f
		tol := f.frame + 0.002
		switch {
		case !f.firstSync:
			probs = append(probs, fmt.Sprintf("segment %d does not start with a keyframe", i))
		case math.Abs(f.firstStart-planned[i]) > tol || math.Abs(f.start-planned[i]) > tol:
			probs = append(probs, fmt.Sprintf("segment %d starts at %.3fs (first frame %.3fs), planned %.3fs", i, f.start, f.firstStart, planned[i]))
		}
	}
	if len(picks) >= 2 && picks[1] == picks[0]-1 {
		a, okA := frags[picks[1]]
		b, okB := frags[picks[0]]
		if okA && okB && math.Abs(a.end-b.start) > max(a.frame, b.frame)+0.002 {
			probs = append(probs, fmt.Sprintf("segment %d ends at %.3fs but segment %d starts at %.3fs", picks[1], a.end, picks[0], b.start))
		}
	}
	return probs
}

// checkRendition fetches a rendition's init segment and some media
// segments. tv is the variant of a transcoded video rendition (nil
// otherwise), whose segments are checked further (transcodeProblems).
func (k *checker) checkRendition(name string, m *mediaFetcher, rd rendition, ffprobe string, tv *apigen.VideoVariant) bool {
	label := fmt.Sprintf("%s: %s %s", name, rd.kind, m.short(rd.url))
	if probs := signedHeaderProblems(rd.hdr, resPlaylist); len(probs) > 0 {
		k.fail("%s: %s", label, strings.Join(probs, "; "))
		return false
	}
	if probs := rd.pl.lint(rd.kind != "subtitles"); len(probs) > 0 {
		k.fail("%s: %s", label, strings.Join(probs, "; "))
		return false
	}
	if rd.kind == "subtitles" {
		// Like the other renditions: the first, middle and last segment,
		// so that the work stays bounded whatever the playlist lists.
		for _, i := range segmentPicks(len(rd.pl.Segments)) {
			s := rd.pl.Segments[i]
			su, err := m.resolve(rd.url, s.URI)
			if err != nil {
				k.fail("%s: %v", label, err)
				return false
			}
			resp, b, err := m.getOK(su, maxMediaBody)
			if err != nil || !isWebVTT(b) {
				k.fail("%s: segment %s: %v (WebVTT %v)", label, m.short(su), err, isWebVTT(b))
				return false
			}
			if probs := signedHeaderProblems(resp.Header, resMedia); len(probs) > 0 {
				k.fail("%s: segment %s: %s", label, m.short(su), strings.Join(probs, "; "))
				return false
			}
		}
		return true
	}
	mu, err := m.resolve(rd.url, rd.pl.MapURI)
	if err != nil {
		k.fail("%s: %v", label, err)
		return false
	}
	resp, initSeg, err := m.getOK(mu, maxMediaBody)
	if err != nil || boxType(initSeg) != "ftyp" {
		k.fail("%s: init %s: %v (first box %q)", label, m.short(mu), err, boxType(initSeg))
		return false
	}
	if probs := signedHeaderProblems(resp.Header, resMedia); len(probs) > 0 {
		k.fail("%s: init %s: %s", label, m.short(mu), strings.Join(probs, "; "))
		return false
	}
	file := slices.Clone(initSeg)
	picks := segmentPicks(len(rd.pl.Segments))
	if tv != nil {
		picks = transcodePicks(len(rd.pl.Segments))
	}
	var segs [][]byte
	for _, i := range picks {
		su, err := m.resolve(rd.url, rd.pl.Segments[i].URI)
		if err != nil {
			k.fail("%s: %v", label, err)
			return false
		}
		resp, b, err := m.getOK(su, maxMediaBody)
		if bt := boxType(b); err != nil || (bt != "moof" && bt != "styp" && bt != "sidx") {
			k.fail("%s: segment %d: %v (first box %q)", label, i, err, bt)
			return false
		}
		if probs := signedHeaderProblems(resp.Header, resMedia); len(probs) > 0 {
			k.fail("%s: segment %d: %s", label, i, strings.Join(probs, "; "))
			return false
		}
		segs = append(segs, b)
	}
	if tv != nil {
		if probs := transcodeProblems(*tv, rd.pl, initSeg, picks, segs); len(probs) > 0 {
			k.fail("%s: %s", label, strings.Join(probs, "; "))
			return false
		}
	}
	// ffprobe reads the segments in timeline order.
	order := slices.Clone(picks)
	slices.Sort(order)
	for _, i := range order {
		file = append(file, segs[slices.Index(picks, i)]...)
	}
	if ffprobe != "" {
		want := ""
		if tv != nil {
			want = "h264"
		}
		if err := k.probe(ffprobe, file, rd.kind, want); err != nil {
			k.fail("%s: ffprobe: %v", label, err)
			return false
		}
	}
	return true
}

// probe writes the init segment and the fetched segments to a temporary
// file and asks ffprobe what it holds. mediavaultctl is the test client, so it
// may run ffprobe on what the server produced; the arguments are fixed.
// codec, when set, is the codec the stream must have.
func (k *checker) probe(ffprobe string, data []byte, kind, codec string) error {
	f, err := os.CreateTemp("", "mediavaultctl-probe-*.mp4")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(k.ctx, 30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "stream=codec_type,codec_name", "-of", "json", "file:"+f.Name())
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: %s", err, truncateText(strings.TrimSpace(stderr.String()), 200))
	}
	var res struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return fmt.Errorf("output: %w", err)
	}
	for _, s := range res.Streams {
		if s.CodecType == kind && s.CodecName != "" && (codec == "" || s.CodecName == codec) {
			return nil
		}
	}
	return fmt.Errorf("no %s stream in %+v", kind, res.Streams)
}

// checkSubtitles fetches every deliverable subtitle's WebVTT URL.
func (k *checker) checkSubtitles(name string, m *mediaFetcher, u string, ps *apigen.PlaySession) bool {
	for _, s := range ps.SubtitleTracks {
		if s.URL == nil {
			continue
		}
		su, err := m.signedPath(*s.URL)
		if err != nil {
			k.fail("%s: subtitle %s: %v", name, s.Key, err)
			return false
		}
		resp, b, err := m.getOK(su, maxMediaBody)
		if err != nil || !isWebVTT(b) || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/vtt") {
			k.fail("%s: subtitle %s: %v, WebVTT %v, Content-Type %q", name, s.Key, err, isWebVTT(b), headerOf(resp, "Content-Type"))
			return false
		}
		if probs := signedHeaderProblems(resp.Header, resMedia); len(probs) > 0 {
			k.fail("%s: subtitle %s: %s", name, s.Key, strings.Join(probs, "; "))
			return false
		}
	}
	return true
}

// checkTampered: a signed URL with one character of its signature changed
// is a 404, like any other failure.
func (k *checker) checkTampered(name string, m *mediaFetcher, u string) bool {
	rest := strings.TrimPrefix(u, m.base+m.route)
	id, rest, _ := strings.Cut(rest, "/")
	tok, res, _ := strings.Cut(rest, "/")
	if tok == "" {
		return true
	}
	// A character in the middle: the last one of unpadded base64 may carry
	// only padding bits that a lenient decoder ignores.
	i := len(tok) / 2
	flip := byte('A')
	if tok[i] == 'A' {
		flip = 'B'
	}
	bad := m.base + m.route + id + "/" + tok[:i] + string(flip) + tok[i+1:] + "/" + res
	fake := &mediaFetcher{c: m.c, hc: m.hc, base: m.base, route: m.route, prefix: m.base + m.route + id + "/"}
	resp, _, err := fake.get("GET", bad, nil, 1<<16)
	if err != nil || resp.StatusCode != http.StatusNotFound {
		k.fail("%s: tampered signature: %v, want 404", name, statusOf(resp, err))
		return false
	}
	return true
}

// checkGet reads the session back: the same signed URL (URLs are issued
// once, at creation), live, and listed among the caller's sessions.
func (k *checker) checkGet(name string, ps *apigen.PlaySession) bool {
	r, err := k.cl.GetPlaySessionWithResponse(k.ctx, ps.ID)
	if err := check(r, err); err != nil {
		k.fail("%s: get: %v", name, err)
		return false
	}
	np := r.JSON200
	if np.ID != ps.ID || np.Mode != ps.Mode || str(np.URL) != str(ps.URL) || np.ExpiresAt == nil || ps.ExpiresAt == nil || *np.ExpiresAt != *ps.ExpiresAt || np.EndedAt != nil {
		k.fail("%s: get changed the session: id %s mode %s, url or expires_at differ, or ended", name, np.ID, np.Mode)
		return false
	}
	l, err := k.cl.ListPlaySessionsWithResponse(k.ctx, &apigen.ListPlaySessionsParams{})
	if err := check(l, err); err != nil {
		k.fail("%s: list play sessions: %v", name, err)
		return false
	}
	if !slices.ContainsFunc(l.JSON200.Items, func(p apigen.PlaySession) bool { return p.ID == ps.ID }) {
		k.fail("%s: the live session is not among the caller's play sessions", name)
		return false
	}
	return true
}

// checkEnded: after a stop, the caller's own session answers 404
// play_session_ended.
func (k *checker) checkEnded(name, id string) bool {
	r, err := k.cl.GetPlaySessionWithResponse(k.ctx, id)
	err = check(r, err)
	var pe *ProblemError
	if !errors.As(err, &pe) || pe.Status != http.StatusNotFound || pe.Problem.Code != "play_session_ended" {
		k.fail("%s: get after stop: %v, want 404 play_session_ended", name, err)
		return false
	}
	return true
}

// eventLog collects a stream's events in the background so that a check
// can wait for an event that may already have arrived.
type eventLog struct {
	mu     sync.Mutex
	events []sseEvent
	err    error
	more   chan struct{} // closed and replaced on every change
}

func newEventLog(st *eventStream) *eventLog {
	l := &eventLog{more: make(chan struct{})}
	go func() {
		for {
			ev, err := st.Next()
			l.mu.Lock()
			if err != nil {
				l.err = err
			} else {
				l.events = append(l.events, ev)
			}
			close(l.more)
			l.more = make(chan struct{})
			l.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return l
}

// mark is the position after the events received so far.
func (l *eventLog) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

// wait returns the first event at or after from that matches, waiting up
// to timeout for it.
func (l *eventLog) wait(from int, timeout time.Duration, match func(sseEvent) bool) (sseEvent, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		l.mu.Lock()
		for i := from; i < len(l.events); i++ {
			if match(l.events[i]) {
				ev := l.events[i]
				l.mu.Unlock()
				return ev, nil
			}
		}
		err, more := l.err, l.more
		l.mu.Unlock()
		if err != nil {
			return sseEvent{}, fmt.Errorf("stream ended: %w", err)
		}
		select {
		case <-more:
		case <-deadline.C:
			return sseEvent{}, fmt.Errorf("no such event within %s", timeout)
		}
	}
}

// matchEvent matches an event of a type whose JSON data, decoded into v,
// satisfies ok.
func matchEvent[T any](typ string, ok func(T) bool) func(sseEvent) bool {
	return func(ev sseEvent) bool {
		if ev.Type != typ {
			return false
		}
		var v T
		return json.Unmarshal(ev.Data, &v) == nil && ok(v)
	}
}

// peer returns a command context for another profile of the same user.
func (k *checker) peer(profile string) *cmdCtx {
	p := &cmdCtx{ctx: k.ctx, env: k.env, g: k.g}
	p.g.profile = profile
	return p
}

// resumePoint is a position that creates a resume entry for an item of
// this duration, if there is one. By the rules of setItemProgress a
// position in the first 30 s or the first 5% does not, nor one in the last
// 10%, which marks the item played; the point keeps a margin from both.
func resumePoint(durMS int64) (int64, bool) {
	p := max(durMS/2, 31_000)
	end := durMS * 85 / 100
	if durMS > 600_000 {
		end = min(end, durMS-75_000)
	}
	return p, p < end && p*20 >= durMS
}

func resumable(durMS int64) bool {
	_, ok := resumePoint(durMS)
	return ok
}

func checkProgress(k *checker, args []string) error {
	fs := k.flags("check progress")
	peerName := fs.String("peer", "", "profile of a second device signed in as the same user (required)")
	itemID := fs.String("item", "", "item to play (default: the longest playable item, preferring an episode with a next episode)")
	prof := fs.String("device-profile", defaultProfile, "capabilities to claim")
	wait := fs.Duration("wait", 10*time.Second, "how long to wait for each event")
	maxItems := fs.Int("max", 200, "most items to consider when choosing one")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *peerName == "" || *peerName == k.g.profile {
		return usagef("check progress needs --peer PROFILE: another profile signed in as the same user")
	}
	caps, ok := capabilities(*prof)
	if !ok {
		return usagef("unknown device profile %q", *prof)
	}
	ccl, err := k.coreClient()
	if err != nil {
		return err
	}
	me, err := ccl.GetMeWithResponse(k.ctx)
	if err := check(me, err); err != nil {
		k.fail("this profile: %v", err)
		return nil
	}
	peer := k.peer(*peerName)
	pccl, err := peer.coreClient()
	if err != nil {
		return err
	}
	pcl, err := peer.client()
	if err != nil {
		return err
	}
	pme, err := pccl.GetMeWithResponse(k.ctx)
	if err := check(pme, err); err != nil {
		k.fail("peer profile %q: %v", *peerName, err)
		return nil
	}
	if pme.JSON200.ID != me.JSON200.ID {
		k.fail("peer profile %q is user %s, this profile is %s", *peerName, pme.JSON200.ID, me.JSON200.ID)
		return nil
	}
	if peer.sess.prof.DeviceID != "" && peer.sess.prof.DeviceID == k.sess.prof.DeviceID {
		k.fail("both profiles are the same device %s", k.sess.prof.DeviceID)
		return nil
	}

	d, err := k.pickProgressItem(*itemID, *maxItems, caps)
	if err != nil {
		k.fail("choose an item: %v", err)
		return nil
	}
	durMS := int64(0)
	if d.Versions[0].DurationMs != nil {
		durMS = *d.Versions[0].DurationMs
	}
	before := d.UserData
	name := fmt.Sprintf("item %s %q", d.ID, d.Title)
	nextUp := func(h *apigen.Home) []apigen.ItemSummary { return h.NextUp }
	// Next up before the play: finishing the item must move it on, so the
	// next episode must not be there already.
	nextBefore := d.NextEpisodeID != nil && k.inHome(pcl, *d.NextEpisodeID, nextUp)

	ctx, cancel := context.WithCancel(k.ctx)
	defer cancel()
	st, err := peer.openEvents(ctx)
	if err != nil {
		k.fail("peer event stream: %v", err)
		return nil
	}
	defer st.Close()
	log := newEventLog(st)
	if _, err := log.wait(0, *wait, func(ev sseEvent) bool { return ev.Type == "hello" }); err != nil {
		k.fail("peer stream: hello: %v", err)
		return nil
	}
	if first, _ := log.wait(0, 0, func(sseEvent) bool { return true }); first.Type != "hello" {
		k.fail("peer stream: first event is %q, not hello", first.Type)
	} else {
		k.pass("peer stream opens with hello")
	}

	// Play on this device; the peer sees it start.
	mark := log.mark()
	prefer := apigen.PlaybackPreferenceAuto
	r, err := k.cl.CreatePlaySessionWithResponse(k.ctx, nil, apigen.PlaySessionRequest{ItemID: d.ID, Capabilities: caps, Prefer: &prefer})
	if err := check(r, err); err != nil {
		k.fail("%s: create play session: %v", name, err)
		return nil
	}
	ps := r.JSON201
	if ps.DurationMs > 0 {
		durMS = ps.DurationMs
	}
	myDevice := k.sess.prof.DeviceID
	isPlayback := func(state apigen.PlaybackState, pos int64) func(apigen.EventPlayback) bool {
		return func(e apigen.EventPlayback) bool {
			return e.PlaySessionID == ps.ID && e.ItemID == d.ID && e.State == state && (pos < 0 || e.PositionMs == pos) &&
				(myDevice == "" || e.DeviceID == myDevice)
		}
	}
	k.expectEvent(log, mark, *wait, "playback.started", "peer sees playback.started", matchEvent("playback.started", isPlayback(apigen.PlaybackStatePlaying, -1)))

	// Pause at a resumable point: a pause is always stored, so the peer
	// sees the position.
	mid, canResume := resumePoint(durMS)
	if !canResume {
		mid = durMS / 2
	}
	mark = log.mark()
	pr, err := k.cl.ReportProgressWithResponse(k.ctx, ps.ID, apigen.ProgressReport{PositionMs: mid, State: apigen.ProgressStatePaused})
	if err := check(pr, err); err != nil {
		k.fail("%s: report progress: %v", name, err)
	} else {
		k.pass("%s: progress %dms of %dms reported", name, mid, durMS)
	}
	k.expectEvent(log, mark, *wait, "playback.progress", "peer sees playback.progress paused", matchEvent("playback.progress", isPlayback(apigen.PlaybackStatePaused, mid)))
	if canResume {
		k.expectEvent(log, mark, *wait, "user_data.changed", "peer sees the resume position", matchEvent("user_data.changed", func(e apigen.EventUserDataChanged) bool {
			return e.ItemID == d.ID && e.PositionMs == mid
		}))
		if k.inHome(pcl, d.ID, func(h *apigen.Home) []apigen.ItemSummary { return h.ContinueWatching }) {
			k.pass("%s: in the peer's continue watching", name)
		} else {
			k.fail("%s: not in continue watching after progress at %dms", name, mid)
		}
	} else {
		k.note("%s lasts %dms: too short for a resume entry, continue watching not checked", name, durMS)
	}

	// Stop near the end: the item is played and next up moves on.
	end := durMS * 95 / 100
	mark = log.mark()
	sr, err := k.cl.StopPlaySessionWithResponse(k.ctx, ps.ID, apigen.StopPlaybackRequest{PositionMs: &end})
	if err := check(sr, err); err != nil {
		k.fail("%s: stop: %v", name, err)
		return nil
	}
	k.expectEvent(log, mark, *wait, "playback.stopped", "peer sees playback.stopped", matchEvent("playback.stopped", isPlayback(apigen.PlaybackStateStopped, -1)))
	k.expectEvent(log, mark, *wait, "user_data.changed", "peer sees the item played", matchEvent("user_data.changed", func(e apigen.EventUserDataChanged) bool {
		return e.ItemID == d.ID && e.Played && e.PositionMs == 0 && e.PlayCount > before.PlayCount
	}))
	delete(k.details, d.ID)
	if after, err := k.detail(d.ID); err != nil {
		k.fail("%s: %v", name, err)
	} else if !after.UserData.Played || after.UserData.PlayCount != before.PlayCount+1 || after.UserData.PositionMs != 0 {
		k.fail("%s: after finishing: played %v, play count %d (was %d), position %d", name, after.UserData.Played, after.UserData.PlayCount, before.PlayCount, after.UserData.PositionMs)
	} else {
		k.pass("%s: played, play count %d", name, after.UserData.PlayCount)
	}
	if k.inHome(pcl, d.ID, func(h *apigen.Home) []apigen.ItemSummary { return h.ContinueWatching }) {
		k.fail("%s: still in continue watching after it was played", name)
	} else {
		k.pass("%s: no longer in continue watching", name)
	}
	if d.NextEpisodeID != nil {
		switch {
		case nextBefore:
			k.fail("%s: next episode %s was in next up before the play: next up did not advance", name, *d.NextEpisodeID)
		case !k.inHome(pcl, *d.NextEpisodeID, nextUp):
			k.fail("%s: next episode %s not in next up", name, *d.NextEpisodeID)
		case k.inHome(pcl, d.ID, nextUp):
			k.fail("%s: still in next up after it was played", name)
		default:
			k.pass("%s: next up is the next episode %s", name, *d.NextEpisodeID)
		}
	} else {
		k.note("%s has no next episode: next up not checked", name)
	}
	if r, err := k.cl.ReportProgressWithResponse(k.ctx, ps.ID, apigen.ProgressReport{PositionMs: 1, State: apigen.ProgressStatePlaying}); err != nil || r.StatusCode() != http.StatusNotFound {
		k.fail("%s: progress on a stopped play session: %v, want 404", name, statusOrResp(r, err))
	} else {
		k.pass("%s: progress on a stopped play session is 404", name)
	}

	// Manual progress without a session reaches the peer too.
	if canResume {
		mark = log.mark()
		ur, err := k.cl.SetItemProgressWithResponse(k.ctx, d.ID, apigen.SetProgressRequest{PositionMs: mid})
		if err := check(ur, err); err != nil || ur.JSON200.PositionMs != mid {
			k.fail("%s: set progress: %v", name, err)
		} else {
			k.expectEvent(log, mark, *wait, "user_data.changed", "peer sees a manual resume position", matchEvent("user_data.changed", func(e apigen.EventUserDataChanged) bool {
				return e.ItemID == d.ID && e.PositionMs == mid
			}))
		}
	}

	// Put the item back as it was (the play count stays raised).
	if !before.Played {
		r, err := k.cl.MarkUnplayedWithResponse(k.ctx, d.ID, apigen.PlayedRequest{})
		if err := check(r, err); err != nil {
			k.fail("%s: restore unplayed: %v", name, err)
		}
	}
	r2, err := k.cl.SetItemProgressWithResponse(k.ctx, d.ID, apigen.SetProgressRequest{PositionMs: before.PositionMs})
	if err := check(r2, err); err != nil {
		k.fail("%s: restore position: %v", name, err)
	}
	return nil
}

func statusOrResp(r *apigen.ReportProgressResponse, err error) any {
	if err != nil {
		return err
	}
	return r.StatusCode()
}

func (k *checker) expectEvent(l *eventLog, from int, wait time.Duration, typ, what string, match func(sseEvent) bool) {
	if _, err := l.wait(from, wait, match); err != nil {
		k.fail("%s: %s: %v", what, typ, err)
		return
	}
	k.pass("%s", what)
}

// inHome reports whether an item is in a row of /home as cl sees it.
func (k *checker) inHome(cl *apigen.ClientWithResponses, id string, row func(*apigen.Home) []apigen.ItemSummary) bool {
	r, err := cl.GetHomeWithResponse(k.ctx)
	if err := check(r, err); err != nil {
		k.fail("home: %v", err)
		return false
	}
	return slices.Contains(ids(row(r.JSON200)), id)
}

// pickProgressItem returns the given item or the best one for the check.
func (k *checker) pickProgressItem(id string, max int, caps apigen.Capabilities) (*apigen.ItemDetail, error) {
	if id != "" {
		d, err := k.detail(id)
		if err != nil {
			return nil, err
		}
		if len(d.Versions) == 0 || d.Versions[0].Missing {
			return nil, fmt.Errorf("item %s has no playable version", id)
		}
		return d, nil
	}
	items, err := k.playableItems(max)
	if err != nil {
		return nil, err
	}
	var best *apigen.ItemDetail
	// Prefer, in order: video the profile certainly plays, a duration with
	// a resume point, a next episode, then the longer item.
	score := func(d *apigen.ItemDetail) (bool, bool, bool, int64) {
		var dur int64
		if d.Versions[0].DurationMs != nil {
			dur = *d.Versions[0].DurationMs
		}
		v := d.Versions[0].VideoStreams
		return len(v) > 0 && obviouslyPlayable(caps, v[0]), resumable(dur), d.NextEpisodeID != nil, dur
	}
	better := func(a, b *apigen.ItemDetail) bool {
		ap, ar, an, ad := score(a)
		bp, br, bn, bd := score(b)
		switch {
		case ap != bp:
			return ap
		case ar != br:
			return ar
		case an != bn:
			return an
		}
		return ad > bd
	}
	for _, d := range items {
		if best == nil || better(d, best) {
			best = d
		}
	}
	if best == nil {
		return nil, errors.New("no playable items visible")
	}
	return best, nil
}
