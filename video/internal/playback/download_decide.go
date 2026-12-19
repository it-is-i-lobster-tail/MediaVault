package playback

import (
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Download levels, in the API's order.
const (
	LevelHighest = "highest"
	LevelHigh    = "high"
	LevelMedium  = "medium"
	LevelLow     = "low"
)

// DownloadLevels lists every level in order.
var DownloadLevels = []string{LevelHighest, LevelHigh, LevelMedium, LevelLow}

// Download audio modes, in the API's order.
const (
	AudioLossless = "lossless"
	AudioSurround = "surround"
	AudioStereo   = "stereo"
)

// DownloadAudioModes lists every audio mode in order.
var DownloadAudioModes = []string{AudioLossless, AudioSurround, AudioStereo}

// Download dynamic ranges.
const (
	RangeSource = "source"
	RangeSDR    = "sdr"
)

// Download grant states. A grant is preparing or ready while live and
// ends failed, expired or revoked.
const (
	DownloadPreparing = "preparing"
	DownloadReady     = "ready"
	DownloadFailed    = "failed"
	DownloadExpired   = "expired"
	DownloadRevoked   = "revoked"
)

// Why the server revoked a grant.
const (
	RevokedSignedOut         = "signed_out"
	RevokedAccessRemoved     = "access_removed"
	RevokedFileChanged       = "file_changed"
	RevokedFileRemoved       = "file_removed"
	RevokedDownloadsDisabled = "downloads_disabled" // server switch only
)

// Why a grant failed.
const (
	FailureSourceUnsupported = "source_unsupported"
	FailureEncodeFailed      = "encode_failed"
)

// Why a level is unavailable, in the order they are reported when
// several apply.
const (
	UnavailableNotPermitted       = "not_permitted"
	UnavailableAboveSource        = "above_source"
	UnavailableVideoUnsupported   = "video_unsupported"
	UnavailableNeedsToneMapping   = "needs_tone_mapping"
	UnavailableHDRDisabled        = "hdr_disabled"
	UnavailableEncoderUnavailable = "encoder_unavailable"
)

// encodedLevel is an encoded level's picture size (the display picture's
// shorter side) and bit-rate ceiling.
type encodedLevel struct {
	lines   int
	ceiling int64
}

var encodedLevels = map[string]encodedLevel{
	LevelHigh:   {2160, 25_000_000},
	LevelMedium: {1080, 10_000_000},
	LevelLow:    {720, 5_000_000},
}

// nextLowerLevel is the level below each encoded one; low has none.
var nextLowerLevel = map[string]string{LevelHigh: LevelMedium, LevelMedium: LevelLow}

// An encoded level's VBV peak and size estimate, decided once when the
// grant is made and stored in its plan.
//
// The peak is the level's ceiling, or lower: the highest rate whose bound
// (worker.EncodedMaxBytes over the planned segments) is within the
// source video's own bytes, so a lossy level never comes out larger than
// highest's copy. A tester's synthetic 2160p HEVC source at 12.7 Mb/s
// encoded at high's 25 Mb/s ceiling came out at 1.9 times the copy. The
// source's bytes are the keyframe index's sum when there is one, else its
// video bit rate over the video's span; a source of unknown size keeps
// the ceiling. encodedMinPeak keeps a peak x265 can still make a picture
// with, even if that exceeds a tiny source.
//
// The estimate models x265 at the levels' CRF: the source's rate scaled
// by the pixel ratio to the power encodedPixelExponent (bits do not fall
// as fast as pixels when a picture is scaled down), times
// encodedCodecShare for a source coded less efficiently than HEVC, held
// between encodedEstimateFloor of the peak and the peak. Hard sources
// (noise, grain, synthetic patterns) encode at the peak, whatever the
// model says, so the floor keeps the estimate within 1/0.6 of what a
// continuous encode at the peak gives; the bound adds the VBV buffer per
// segment on top. A source of unknown rate is estimated at the floor.
const (
	encodedMinPeak       = 500_000
	encodedPixelExponent = 0.75
	encodedEstimateFloor = 0.6
)

// encodedCodecShare is the share of a source's rate HEVC needs for the
// same picture: about 0.6 of H.264 and older codecs; HEVC, AV1 and VP9
// sources are already as efficient, and re-encoding them saves nothing
// at the levels' CRF.
func encodedCodecShare(codec string) float64 {
	switch strings.ToLower(codec) {
	case "hevc", "av1", "vp9":
		return 1
	}
	return 0.6
}

// encodedPeak is an encoded level's VBV peak (see above): ceiling, or the
// highest rate, a multiple of 1000, whose worker.EncodedMaxBytes over
// endMs cut into segments segments at fps is at most srcBytes, but never
// under encodedMinPeak. srcBytes 0 is unknown.
func encodedPeak(ceiling, srcBytes, endMs int64, segments int, fps float64) int64 {
	if srcBytes <= 0 || endMs <= 0 || segments <= 0 {
		return ceiling
	}
	fit := func(r int64) bool { return worker.EncodedMaxBytes(int(r), endMs, segments, fps) <= srcBytes }
	if fit(ceiling) {
		return ceiling
	}
	// EncodedMaxBytes is about r/8 x 1.03 x (seconds + 1.5 per segment)
	// plus fixed overhead: start just above that solution and step down.
	secs := float64(endMs)/1000 + 1.5*float64(segments)
	over := float64(worker.EncodedMaxBytes(1000, endMs, segments, fps)) - 1000*secs/8*1.03
	r := int64((float64(srcBytes)-over)*8/1.03/secs)/1000*1000 + 1000
	r = min(r, ceiling)
	for r >= encodedMinPeak && !fit(r) {
		r -= 1000
	}
	return max(r, encodedMinPeak)
}

// encodedEstimate is an encoded level's estimated average video rate (see
// above) for a w x h picture from source video v of srcRate bits per
// second (0 unknown) at display size dw x dh, under peak.
func encodedEstimate(v worker.VideoStream, srcRate int64, w, h, dw, dh int, peak int64) int64 {
	floor := int64(float64(peak) * encodedEstimateFloor)
	if srcRate <= 0 || dw <= 0 || dh <= 0 {
		return floor
	}
	ratio := math.Min(float64(w)*float64(h)/(float64(dw)*float64(dh)), 1)
	model := float64(srcRate) * math.Pow(ratio, encodedPixelExponent) * encodedCodecShare(v.Codec)
	return int64(math.Min(math.Max(model, float64(floor)), float64(peak)))
}

// levelCeiling is an encoded level's bit-rate ceiling: the worker's, when
// it says, else the documented default.
func levelCeiling(level string, enc *worker.HealthDownloads) int64 {
	if enc != nil && enc.MaxRate[level] > 0 {
		return int64(enc.MaxRate[level])
	}
	return encodedLevels[level].ceiling
}

// maxSurroundChannels is what surround mode keeps at most: 5.1.
const maxSurroundChannels = 6

// DownloadChoice is what a client asks of a download.
type DownloadChoice struct {
	Level string
	// AudioMode is one of DownloadAudioModes; empty picks the level's
	// default (lossless for highest, surround otherwise).
	AudioMode string
	// AudioStreams are the source audio stream indexes to include, each
	// once, in the order given; nil means every audio stream of the file.
	AudioStreams []int
	// DynamicRange is RangeSource (or empty) or RangeSDR.
	DynamicRange string
}

// DefaultAudioMode is a level's default audio mode.
func DefaultAudioMode(level string) string {
	if level == LevelHighest {
		return AudioLossless
	}
	return AudioSurround
}

// normalize fills the defaults and checks the names.
func (c DownloadChoice) normalize() (DownloadChoice, error) {
	if !slices.Contains(DownloadLevels, c.Level) {
		return c, invalid("level must be one of highest, high, medium, low")
	}
	if c.AudioMode == "" {
		c.AudioMode = DefaultAudioMode(c.Level)
	}
	if !slices.Contains(DownloadAudioModes, c.AudioMode) {
		return c, invalid("audio.mode must be one of lossless, surround, stereo")
	}
	if c.AudioStreams != nil && len(c.AudioStreams) == 0 {
		// The spec's minItems: absent means every stream; a grant without
		// audio is not a choice.
		return c, invalid("audio.streams must name at least one stream (leave it out for every stream)")
	}
	switch c.DynamicRange {
	case "":
		c.DynamicRange = RangeSource
	case RangeSource, RangeSDR:
	default:
		return c, invalid("dynamic_range must be source or sdr")
	}
	return c, nil
}

// DownloadUnavailableError says why a level cannot be delivered. Reason is
// one of the Unavailable* constants.
type DownloadUnavailableError struct {
	Reason string
	Detail string
}

func (e *DownloadUnavailableError) Error() string {
	return "playback: download level unavailable: " + e.Reason + ": " + e.Detail
}

// LevelOption is what one level would deliver for a file and client.
type LevelOption struct {
	Level     string
	Available bool
	// Reason is set when not Available.
	Reason string
	// Video is nil when the level cannot say what it would deliver.
	Video *VideoOption
	// VideoBytes and Bytes (the video with the level's default audio for
	// every audio stream) are estimates; 0 when unknown.
	VideoBytes int64
	Bytes      int64
}

// VideoOption is the video a level would deliver.
type VideoOption struct {
	Codec    string
	Profile  string
	Delivery string // DeliveryCopy or DeliveryTranscode
	Width    int
	Height   int
	HDR      string
	BitDepth int
	// BitRate is the estimated average, 0 when unknown.
	BitRate int64
	// MaxBitRate is an encoded level's ceiling, 0 for a copy.
	MaxBitRate int64
}

// AudioOption is one source audio stream and what each mode makes of it.
type AudioOption struct {
	Stream      int
	SourceCodec string
	Channels    int
	Language    string
	Title       string
	Default     bool
	Name        string
	Modes       []AudioModeOption // one per DownloadAudioModes, in order
}

// AudioModeOption is what one audio mode makes of one stream.
type AudioModeOption struct {
	Mode     string
	Codec    string // API audio codec name
	Channels int
	Delivery string
	BitRate  int64
	Bytes    int64
}

// downloadCaps are the capabilities a copied download is decided with:
// a download is played from local storage, so its bit rate is no reason
// to refuse a copy.
func downloadCaps(caps Capabilities) Capabilities {
	caps.MaxVideoBitRate = 0
	return caps
}

// sdrOnly is caps accepting nothing but SDR.
func sdrOnly(caps Capabilities) Capabilities {
	caps.HDR = []string{worker.HDRNone}
	return caps
}

// decideHighest decides the copied video of a highest download: the play
// session copy rules (HLS forced), the bit-rate limit ignored. A file the
// client cannot take as it is answers video_unsupported; sdr of an HDR
// source the client could take answers needs_tone_mapping.
func decideHighest(probe *worker.ProbeResult, caps Capabilities, dynamicRange string) (Plan, error) {
	caps = downloadCaps(caps)
	p, err := Decide(probe, caps, Options{Prefer: PreferHLS})
	if errors.Is(err, ErrInvalid) {
		return Plan{}, err
	}
	if err == nil && p.Transcoded() {
		err = unsupported(ReasonVideoCodec, "the video would have to be transcoded")
	}
	if err != nil {
		detail := "the client cannot take the video as it is"
		var ue *UnsupportedError
		if errors.As(err, &ue) {
			detail = ue.Detail
		}
		return Plan{}, &DownloadUnavailableError{Reason: UnavailableVideoUnsupported, Detail: detail}
	}
	if dynamicRange == RangeSDR && p.Video.HDR != worker.HDRNone {
		if !sdrSource(pickVideo(probe.Video)) {
			return Plan{}, &DownloadUnavailableError{Reason: UnavailableNeedsToneMapping, Detail: unavailableDetail(UnavailableNeedsToneMapping)}
		}
		// Dolby Vision on an SDR base layer: its base layer, which is SDR.
		if p, err = Decide(probe, sdrOnly(caps), Options{Prefer: PreferHLS}); err != nil || p.Transcoded() {
			return Plan{}, &DownloadUnavailableError{Reason: UnavailableVideoUnsupported, Detail: "the client cannot take the video as it is"}
		}
	}
	return p, nil
}

// encodedOption works out an encoded level: its reason when unavailable
// (in the documented order) and, where it can say, the video it would
// deliver.
func encodedOption(level string, probe *worker.ProbeResult, caps Capabilities, dynamicRange string, set DownloadSettings, gopBytes int64, enc *worker.HealthDownloads) (string, *VideoOption) {
	lv := encodedLevels[level]
	lv.ceiling = levelCeiling(level, enc)
	permitted := slices.Contains(set.Levels, level)
	if probe == nil || len(probe.Video) == 0 {
		if !permitted {
			return UnavailableNotPermitted, nil
		}
		return UnavailableVideoUnsupported, nil
	}
	caps = caps.normalized()
	v := pickVideo(probe.Video)
	dw, dh := displaySize(v)
	short := min(dw, dh)
	var vo *VideoOption
	if dw > 0 && dh > 0 {
		w, h := dw, dh
		if short > lv.lines {
			w, h = rungSize(dw, dh, lv.lines)
		} else {
			w, h = evenDown(w), evenDown(h)
		}
		// The source's video bytes over the span the encode covers, and
		// its rate.
		endMs := videoEndMs(v, probe)
		srcBytes, srcRate := gopBytes, videoBitRate(v, probe)
		if srcBytes > 0 && endMs > 0 {
			srcRate = int64(float64(srcBytes) * 8000 / float64(endMs))
		} else {
			srcBytes = bytesFor(srcRate, endMs)
		}
		peak := lv.ceiling
		if segs, err := FixedSegments(endMs); err == nil {
			peak = encodedPeak(lv.ceiling, srcBytes, endMs, segs.Len(), v.FrameRate)
		}
		vo = &VideoOption{Codec: "hevc", Delivery: DeliveryTranscode, Width: w, Height: h, MaxBitRate: peak,
			BitRate: encodedEstimate(v, srcRate, w, h, dw, dh, peak)}
	}
	// The range the encode would carry: SDR stays SDR (Main, 8-bit);
	// HDR10, HDR10+ and Dolby Vision on an HDR10 base become HDR10; HLG
	// and Dolby Vision on an HLG base stay HLG (Main 10). Anything else
	// would need tone mapping.
	hdr, toneMap := worker.HDRNone, false
	if !sdrSource(v) {
		switch v.HDR {
		case worker.HDR10, worker.HDR10Plus:
			hdr = worker.HDR10
		case worker.HDRHLG:
			hdr = worker.HDRHLG
		case worker.HDRDolbyVision:
			switch {
			case v.DVProfile == 5:
				toneMap = true
			case v.DVBLCompatID == 1 || v.DVBLCompatID == 6:
				hdr = worker.HDR10
			case v.DVBLCompatID == 4:
				hdr = worker.HDRHLG
			default:
				toneMap = true
			}
		default:
			toneMap = true
		}
		if dynamicRange == RangeSDR {
			toneMap = true
		}
	}
	reason := UnavailableEncoderUnavailable
	switch {
	case !permitted:
		reason = UnavailableNotPermitted
	case nextLowerLevel[level] != "" && dw > 0 && short <= encodedLevels[nextLowerLevel[level]].lines:
		reason = UnavailableAboveSource
	case !slices.Contains(caps.VideoCodecs, "hevc") || vo == nil || !fits(vo.Width, vo.Height, caps.MaxWidth, caps.MaxHeight) ||
		!workerFits(vo.Width, vo.Height) || !slices.Contains(decodableVideo, strings.ToLower(v.Codec)) || probe.DurationMS <= 0:
		reason = UnavailableVideoUnsupported
	case toneMap || hdr != worker.HDRNone && !slices.Contains(caps.HDR, hdr):
		reason = UnavailableNeedsToneMapping
	case hdr != worker.HDRNone && !set.LossyHDR:
		reason = UnavailableHDRDisabled
	case enc != nil:
		// The worker encodes downloads (its health says so).
		reason = ""
	}
	if vo != nil {
		if toneMap {
			// No range to describe: the level would need tone mapping.
			return reason, nil
		}
		vo.HDR, vo.Profile, vo.BitDepth = hdr, "Main", 8
		if hdr != worker.HDRNone {
			vo.Profile, vo.BitDepth = "Main 10", 10
		}
	}
	return reason, vo
}

// downloadAudio is what mode makes of audio stream a beside video v.
func downloadAudio(a worker.AudioStream, v worker.VideoStream, mode string, caps Capabilities) (delivery, codec string, channels int) {
	c := strings.ToLower(a.Codec)
	if mode == AudioLossless {
		delivery, codec, channels = audioDelivery(a, caps)
		if delivery == DeliveryCopy && !coversVideo(a, v) {
			delivery, codec, channels = convertingDelivery(c, a.Channels, caps)
		}
		return delivery, codec, channels
	}
	limit := modeChannels(mode, caps)
	if c == "aac" && a.Channels > 0 && a.Channels <= limit && coversVideo(a, v) {
		return DeliveryCopy, "aac", a.Channels
	}
	return DeliveryAAC, "aac", aacChannels(a.Channels, limit)
}

// modeChannels is the most channels surround or stereo mode delivers to
// a client with caps (normalized).
func modeChannels(mode string, caps Capabilities) int {
	if mode == AudioSurround {
		return max(min(maxSurroundChannels, caps.MaxAudioChannels), 1)
	}
	return max(min(2, caps.MaxAudioChannels), 1)
}

// convertDownloadAudio switches a copied audio rendition of a download to
// what its mode converts to (the worker refused to copy it: its audio
// does not cover the video, which the probe did not show).
func convertDownloadAudio(ap *AudioPlan, mode string, caps Capabilities) {
	if mode == AudioLossless {
		convertAudio(ap, caps)
	} else {
		ap.Delivery, ap.OutCodec, ap.OutChannels = DeliveryAAC, "aac", aacChannels(ap.Channels, modeChannels(mode, caps.normalized()))
		ap.Atmos = false
		ap.Codecs = audioCodecString(ap.OutCodec, ap.Delivery, ap.Profile)
	}
	if ap.Delivery == DeliveryAAC {
		ap.BitRate = aacBitRate(ap.OutChannels)
	}
}

// aacChannels is the channel count of AAC made from src channels under
// limit: mono stays mono, and anything above stereo becomes 5.1 when the
// limit allows it, else stereo. 3 to 5 channel sources go up to 5.1
// rather than keep their count, because AAC has no standard layout for
// them that every player maps the same way (ffmpeg's 3 channels are 2.1,
// with an LFE).
func aacChannels(src, limit int) int {
	switch {
	case src == 1 || limit == 1:
		return 1
	case src > 2 && limit >= maxSurroundChannels:
		return maxSurroundChannels
	}
	return 2
}

// aacBitRate is the worker's default AAC rate: 64 kb/s a channel, at least
// stereo's.
func aacBitRate(channels int) int64 {
	return min(64_000*int64(max(channels, 2)), 512_000)
}

// downloadAudioPlan is the AudioPlan of stream a in mode.
func downloadAudioPlan(a worker.AudioStream, v worker.VideoStream, mode string, caps Capabilities) AudioPlan {
	ap := AudioPlan{
		Stream: a.Index, Codec: a.Codec, Profile: a.Profile, Channels: a.Channels,
		Language: a.Language, Title: a.Title, Default: a.Default,
	}
	ap.Delivery, ap.OutCodec, ap.OutChannels = downloadAudio(a, v, mode, caps)
	ap.Atmos = ap.Delivery == DeliveryCopy && ap.OutCodec == "eac3" && a.Atmos
	ap.BitRate = audioBitRate(ap, a.BitRate)
	if ap.Delivery == DeliveryAAC {
		ap.BitRate = aacBitRate(ap.OutChannels)
	}
	ap.Codecs = audioCodecString(ap.OutCodec, ap.Delivery, a.Profile)
	return ap
}

// bytesFor is the size of rate bits/s over durationMs.
func bytesFor(rate, durationMs int64) int64 {
	if rate <= 0 || durationMs <= 0 {
		return 0
	}
	return int64(float64(rate) * float64(durationMs) / 8000)
}

// DecideDownload decides a download: for highest the plan of a copy as an
// HLS play session would make it, for an encoded level one HEVC variant
// (decideEncoded); either way every chosen audio stream is a rendition in
// the chosen mode and the default rendition the file's default stream when
// included, else the first listed. Subtitles and the part are the
// service's. A level that cannot be delivered is a
// *DownloadUnavailableError with the reason the level options give.
// gopBytes is the source video's size from the keyframe index, 0 when
// unknown; it caps an encoded level's peak (encodedPeak). enc is the
// worker's download encoder (its health), nil when it has none: the
// encoded levels are then encoder_unavailable.
func DecideDownload(probe *worker.ProbeResult, caps Capabilities, choice DownloadChoice, set DownloadSettings, gopBytes int64, enc *worker.HealthDownloads) (Plan, error) {
	if err := caps.Validate(); err != nil {
		return Plan{}, err
	}
	choice, err := choice.normalize()
	if err != nil {
		return Plan{}, err
	}
	if probe != nil && choice.AudioStreams != nil {
		// Checked before the level: a bad request is 400 whatever the level.
		seen := map[int]bool{}
		for _, idx := range choice.AudioStreams {
			if seen[idx] || !slices.ContainsFunc(probe.Audio, func(a worker.AudioStream) bool { return a.Index == idx }) {
				return Plan{}, invalid("audio.streams must name audio streams of this file, each once")
			}
			seen[idx] = true
		}
	}
	var p Plan
	if choice.Level != LevelHighest {
		if p, err = decideEncoded(probe, caps, choice, set, gopBytes, enc); err != nil {
			return Plan{}, err
		}
	} else {
		if !slices.Contains(set.Levels, LevelHighest) {
			return Plan{}, &DownloadUnavailableError{Reason: UnavailableNotPermitted, Detail: unavailableDetail(UnavailableNotPermitted)}
		}
		if p, err = decideHighest(probe, caps, choice.DynamicRange); err != nil {
			return Plan{}, err
		}
	}
	ncaps := caps.normalized()
	v := pickVideo(probe.Video)
	streams := choice.AudioStreams
	if streams == nil {
		for _, a := range probe.Audio {
			streams = append(streams, a.Index)
		}
	}
	names := map[int]string{}
	for _, ap := range p.Audio {
		names[ap.Stream] = ap.Name
	}
	p.Audio = make([]AudioPlan, 0, len(streams))
	for _, idx := range streams {
		i := slices.IndexFunc(probe.Audio, func(a worker.AudioStream) bool { return a.Index == idx })
		ap := downloadAudioPlan(probe.Audio[i], v, choice.AudioMode, ncaps)
		ap.Name = names[idx]
		p.Audio = append(p.Audio, ap)
	}
	p.SelectedAudio = -1
	if len(p.Audio) > 0 {
		def := 0
		if i := slices.IndexFunc(p.Audio, func(a AudioPlan) bool { return a.Default }); i >= 0 {
			def = i
		}
		p.Audio[def].Selected = true
		p.SelectedAudio = p.Audio[def].Stream
	}
	return p, nil
}

// unavailableDetail is the client-safe detail of a reason.
func unavailableDetail(reason string) string {
	switch reason {
	case UnavailableNotPermitted:
		return "not_permitted: the server does not offer this level"
	case UnavailableAboveSource:
		return "above_source: the source is not larger than the next lower level"
	case UnavailableVideoUnsupported:
		return "video_unsupported: the client cannot take the video this level would deliver"
	case UnavailableNeedsToneMapping:
		return "needs_tone_mapping: the level would have to convert HDR to SDR"
	case UnavailableHDRDisabled:
		return "hdr_disabled: encoded downloads of HDR sources are turned off"
	}
	return "encoder_unavailable: the server cannot encode this level now"
}

// DownloadOptionsFor lists every level and audio stream of a file for a
// client. gopBytes is the copied video's size from the keyframe index, 0
// when unknown (the stream's bit rate is used then); the encoded levels'
// peaks and estimates come from it as in DecideDownload.
func DownloadOptionsFor(probe *worker.ProbeResult, caps Capabilities, dynamicRange string, set DownloadSettings, gopBytes int64, enc *worker.HealthDownloads) ([]LevelOption, []AudioOption, error) {
	if err := caps.Validate(); err != nil {
		return nil, nil, err
	}
	if probe == nil {
		return nil, nil, unsupported(ReasonNotProbed, "the media file has not been probed")
	}
	if dynamicRange == "" {
		dynamicRange = RangeSource
	}
	ncaps := caps.normalized()
	dur := probe.DurationMS
	var v worker.VideoStream
	if len(probe.Video) > 0 {
		v = pickVideo(probe.Video)
	}

	// Every audio stream in every mode; names as a play session gives them.
	named := make([]AudioPlan, 0, len(probe.Audio))
	for _, a := range probe.Audio {
		named = append(named, AudioPlan{Stream: a.Index, Codec: a.Codec, Profile: a.Profile, Channels: a.Channels, Language: a.Language, Title: a.Title})
	}
	nameAudio(named)
	audio := make([]AudioOption, 0, len(probe.Audio))
	modeBytes := map[string]int64{}
	for i, a := range probe.Audio {
		ao := AudioOption{
			Stream: a.Index, SourceCodec: a.Codec, Channels: a.Channels, Language: a.Language,
			Title: a.Title, Default: a.Default, Name: named[i].Name,
		}
		for _, mode := range DownloadAudioModes {
			ap := downloadAudioPlan(a, v, mode, ncaps)
			mo := AudioModeOption{
				Mode: mode, Codec: AudioCodecName(ap.OutCodec), Channels: ap.OutChannels,
				Delivery: ap.Delivery, BitRate: ap.BitRate, Bytes: bytesFor(ap.BitRate, dur),
			}
			modeBytes[mode] += mo.Bytes
			ao.Modes = append(ao.Modes, mo)
		}
		audio = append(audio, ao)
	}

	levels := make([]LevelOption, 0, len(DownloadLevels))
	for _, level := range DownloadLevels {
		lo := LevelOption{Level: level}
		if level == LevelHighest {
			p, err := decideHighest(probe, caps, dynamicRange)
			var ue *DownloadUnavailableError
			switch {
			case err == nil:
				vo := &VideoOption{
					Codec: p.Video.Codec, Profile: p.Video.Profile, Delivery: DeliveryCopy, Width: p.Video.Width,
					Height: p.Video.Height, HDR: p.Video.HDR, BitDepth: p.Video.BitDepth, BitRate: p.Video.BitRate,
				}
				lo.Video = vo
				lo.VideoBytes = gopBytes
				if lo.VideoBytes <= 0 {
					lo.VideoBytes = bytesFor(vo.BitRate, dur)
				}
				if !slices.Contains(set.Levels, level) {
					lo.Reason = UnavailableNotPermitted
				}
			case errors.As(err, &ue):
				lo.Reason = ue.Reason
				if !slices.Contains(set.Levels, level) {
					lo.Reason = UnavailableNotPermitted
				}
			default:
				return nil, nil, err
			}
		} else {
			lo.Reason, lo.Video = encodedOption(level, probe, caps, dynamicRange, set, gopBytes, enc)
			if lo.Video != nil {
				lo.VideoBytes = bytesFor(lo.Video.BitRate, dur)
			}
		}
		lo.Available = lo.Reason == ""
		if lo.Video != nil {
			lo.Bytes = lo.VideoBytes + modeBytes[DefaultAudioMode(level)]
		}
		levels = append(levels, lo)
	}
	return levels, audio, nil
}
