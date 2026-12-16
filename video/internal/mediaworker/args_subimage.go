package mediaworker

import "strconv"

// Argument vectors for image subtitle tracks (PGS and VobSub), under the
// same invariant as the others: nothing from a request path or from file
// content, numbers from validated integers, names from fixed tables.

// pgsOutput is the .sup a PGS extraction writes in the job directory.
const pgsOutput = "file:sub.sup"

// pgsOptions are the inputs to pgsArgs.
type pgsOptions struct {
	Input   string
	Formats []string
	Threads int
	// Stream is the absolute index of the PGS stream.
	Stream int
	// OffsetUS is added to every timestamp: minus the container's start
	// time, which puts the track on the protocol timeline.
	OffsetUS int64
}

// pgsArgs builds the ffmpeg vector that copies one PGS stream, unchanged
// but for the timestamp shift, into a raw .sup (each segment with its "PG"
// header carrying PTS and DTS).
func pgsArgs(o pgsOptions) []string {
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	args = append(args, "-copyts",
		"-i", o.Input,
		"-map", "0:"+strconv.Itoa(o.Stream),
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-c:s", "copy",
	)
	if o.OffsetUS != 0 {
		args = append(args, "-output_ts_offset", formatMicros(o.OffsetUS))
	}
	return append(args,
		"-avoid_negative_ts", "disabled",
		"-fflags", "+bitexact",
		"-f", "sup",
		"-y", pgsOutput,
	)
}

// vobsubPacketsOptions are the inputs to vobsubPacketsArgs.
type vobsubPacketsOptions struct {
	Input   string
	Formats []string
	Threads int
	// Stream is the absolute index of the dvd_subtitle stream.
	Stream int
}

// vobsubPacketsEntries is what the VobSub listing asks ffprobe for: the
// container's start, the stream's time base, frame size and codec private
// data (the palette), and every packet's time and bytes.
const vobsubPacketsEntries = "format=start_time:stream=index,codec_name,codec_type,time_base,width,height,extradata:packet=pts,data"

// vobsubPacketsArgs builds the ffprobe vector that lists one dvd_subtitle
// stream's packets with their data as JSON. ffmpeg has no VobSub muxer, so
// the worker writes the .sub and .idx itself from this listing; nothing is
// decoded.
func vobsubPacketsArgs(o vobsubPacketsOptions) []string {
	args := commonInputArgs(o.Formats, o.Threads)
	return append(args,
		"-select_streams", strconv.Itoa(o.Stream),
		"-show_entries", vobsubPacketsEntries,
		"-show_data",
		"-print_format", "json",
		"-i", o.Input,
	)
}
