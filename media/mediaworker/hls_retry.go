package mediaworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Retrying encoded download runs.
//
// An encoded download job's failure becomes a 30-day grant's encode_failed
// verdict, so it must take a deterministic failure, never bad luck. A run
// that fails is therefore restarted, with its slot, at the segment it was
// producing (the segment the failure is "at"), after a short pause:
//
//   - A failure that says nothing about the file (jobError.transient: the
//     process was killed by a signal, the OOM killer's SIGKILL included,
//     or ran out of disk or memory; the worker's own scratch or muxing went
//     wrong) is retried up to encodeTransientTries times at the same
//     segment. If it persists the job fails with CodeInternal, which
//     MediaVault treats as a worker outage, not as a verdict: the grant
//     stays, and its next request re-creates the job.
//   - Any other failure (ffmpeg's error exit, a malformed or misplaced
//     segment) is retried up to encodeVerdictTries times at the same
//     segment and only then fails the job with its own code, the verdict.
//
// A run that gets past the segment it failed at starts counting afresh.

const (
	// encodeVerdictTries is how many runs in a row must fail at the same
	// segment, without an outside cause, before the job takes the verdict.
	encodeVerdictTries = 3
	// encodeTransientTries bounds the runs in a row that fail at the same
	// segment from an outside cause before the job gives up (without a
	// verdict).
	encodeTransientTries = 5
	// encodeRetryPause is the pause before the first retry
	// (hlsManager.encRetryPause, which tests shorten); it doubles for each
	// further one at the same segment.
	encodeRetryPause = time.Second
)

// produceEncode runs r with produce (the job's produce, but for tests),
// retrying a failed run as described above. It returns the failure the job
// should take, or nil.
func (j *hlsJob) produceEncode(ctx context.Context, r *hlsRun, produce func(context.Context, *hlsRun) error) error {
	for {
		err := produce(ctx, r)
		if err == nil || ctx.Err() != nil {
			return err
		}
		je := asJobError(err)
		j.mu.Lock()
		at := r.next
		if at != j.failAt {
			j.failAt, j.failRuns = at, 0
		}
		j.failRuns++
		limit := encodeVerdictTries
		if je.transient {
			limit = encodeTransientTries
		}
		tries := j.failRuns
		retry := tries < limit && !j.closed && j.failed == nil && j.run == r && !r.ended && at < r.end
		if retry {
			// The same run object goes on from the failed segment, so the
			// requests waiting on it keep waiting on it.
			r.start, r.first, r.next = at, at, at
			r.began = time.Now()
		}
		j.mu.Unlock()
		if !retry {
			if je.transient {
				// Not a verdict on the file, whatever happens next.
				return &jobError{code: worker.CodeInternal, msg: je.msg, err: err}
			}
			return err
		}
		j.m.s.log.Warn("hls encode run failed, retrying", "job", j.id, "segment", at, "try", tries,
			"transient", je.transient, "code", je.code, "error", je.Error())
		pause := j.m.encRetryPause << (tries - 1)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
	}
}

// errInitDiffers: a run wrote another init segment than the job's (after
// canonicalTranscodeInit). Its segments are not kept: they might not
// decode after the init a player holds. It is the worker's own muxing that
// went wrong, never a verdict on the file.
var errInitDiffers = &jobError{code: worker.CodeInternal, msg: "init segment differs between runs", transient: true}

// checkEncodedSpan holds encoded segment i, whose pictures end at endUS
// (fragmentsEndUS), to its plan: they must reach the next segment's planned
// start, give or take two frames. A segment that falls short is refused as
// a transient failure, so the run is retried at it, and accepted when the
// retry ends it at the same time: then the source itself has no pictures
// there (a variable frame rate with a gap), and a truncated file (an
// encoder stopped in the middle, which supervise also refuses by its exit)
// would not come out the same twice.
func (j *hlsJob) checkEncodedSpan(i int, endUS int64) error {
	want := j.req.SegmentStartsMS[i+1] * 1000
	if endUS >= want-2*j.spec.frameUS {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if prev, ok := j.shortEnds[i]; ok && max(prev-endUS, endUS-prev) <= 1000 {
		return nil
	}
	if j.shortEnds == nil {
		j.shortEnds = map[int]int64{}
	}
	j.shortEnds[i] = endUS
	return &jobError{code: worker.CodeInternal, msg: "segment shorter than planned", transient: true,
		err: fmt.Errorf("segment %d ends at %dus, the next is planned at %dus", i, endUS, want)}
}

// fileETag is the strong entity tag of size bytes of the file at path
// from off: a hash of the bytes, so the same bytes (a copy, or an encoder
// that happens to repeat itself) have the same tag and a different encode
// of the same segment has another.
func fileETag(path string, off, size int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, off, size)); err != nil {
		return "", err
	}
	return etagOf(h.Sum(nil)), nil
}

// dataETag is fileETag of bytes in memory.
func dataETag(b []byte) string {
	sum := sha256.Sum256(b)
	return etagOf(sum[:])
}

// etagOf spells a hash as a strong entity tag of 32 hex digits.
func etagOf(sum []byte) string { return httprange.ETag(hex.EncodeToString(sum[:16])) }
