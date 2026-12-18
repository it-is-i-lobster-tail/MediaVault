#!/bin/sh
# Test-only (the gotest stage of mediavault-media.Dockerfile): installed as
# ffmpeg and ffprobe ahead of Debian's on PATH, it sends the worker's own
# runs to the image's trimmed build and everything else (the tests' fixture
# generation, their encoder checks and their output checks) to Debian's
# full ffmpeg. The worker's runs are: every media job (each opens its input
# under -protocol_whitelist), the NVENC check (its colour source), and the
# start-up check's version queries and component listings, which run in a
# start-* directory of the scratch area (a test's own listing does not).
tool=${0##*/}
trimmed="/opt/trimmed/$tool"
case "${PWD##*/}" in
start-*)
	exec "$trimmed" "$@"
	;;
esac
for a in "$@"; do
	case "$a" in
	-protocol_whitelist | color=c=black:*)
		exec "$trimmed" "$@"
		;;
	esac
done
exec "/usr/bin/$tool" "$@"
