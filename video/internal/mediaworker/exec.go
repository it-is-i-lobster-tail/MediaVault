package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Output caps for child processes. A child that exceeds the stdout cap is
// killed at once (whole process group); past the stderr cap output is
// discarded so the child is never blocked on a full pipe.
const (
	maxStdout = 8 << 20
	maxStderr = 64 << 10
)

// capBuffer keeps the first max bytes written to it and calls onOverflow
// once when more arrive.
type capBuffer struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	max        int
	overflow   bool
	onOverflow func()
}

func (c *capBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	room := c.max - c.buf.Len()
	if len(p) <= room {
		c.buf.Write(p)
		return len(p), nil
	}
	if room > 0 {
		c.buf.Write(p[:room])
	}
	if !c.overflow {
		c.overflow = true
		if c.onOverflow != nil {
			c.onOverflow()
		}
	}
	return len(p), nil
}

func (c *capBuffer) bytes() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Bytes(), c.overflow
}

// runResult is what a finished child produced.
type runResult struct {
	Stdout         []byte
	Stderr         []byte
	StdoutOverflow bool
}

var (
	// errTimeout marks a child killed because its context deadline passed.
	errTimeout = errors.New("process timed out")
	// errOutputTooLarge marks a child killed because its stdout or an
	// output file exceeded its cap.
	errOutputTooLarge = errors.New("process output too large")
)

// runOpts configures one child.
type runOpts struct {
	// Dir is the child's working directory, HOME and TMPDIR: the job's own
	// scratch directory.
	Dir string
	// Input, when non-nil, becomes the child's fd 3.
	Input *os.File
	// Outputs are files the child writes; each is watched while it runs
	// and the child is killed when one grows past MaxOutputBytes.
	Outputs        []string
	MaxOutputBytes int64
	// Stdout, when set, receives the child's stdout as it is produced
	// instead of the capped in-memory buffer. An error from it kills the
	// child and becomes run's error.
	Stdout io.Writer
	// Env is added to the child's environment ("NAME=value" entries from
	// Config.GPUEnv, for children that use the GPU).
	Env []string
}

// outputWatchInterval is how often output files are checked while a child
// runs. Children get no RLIMIT_FSIZE (Go cannot set rlimits on a child
// without unsafe or x/sys, both outside the allowed dependencies), so this
// watch is what bounds an output file: a child can overshoot the cap by
// what it writes in one interval before it is killed.
const outputWatchInterval = 20 * time.Millisecond

// newCmd builds the one kind of child the worker starts: never through a
// shell, with an empty environment except PATH, HOME, TMPDIR and LC_ALL
// (and, for a child that uses the GPU, the operator's extraEnv), stdin on
// /dev/null, the input (if any) as fd 3, its own process group, and a
// cancel that kills the whole group.
func newCmd(ctx context.Context, bin string, args []string, dir string, input *os.File, extraEnv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + dir,
		"TMPDIR=" + dir,
		"LC_ALL=C",
	}, extraEnv...)
	cmd.Stdin = nil // /dev/null
	if input != nil {
		// On Linux the child re-opens /proc/self/fd/3 with its own offset.
		// Elsewhere /dev/fd/3 duplicates the descriptor, so the child shares
		// the offset of the worker's open file description, which an
		// earlier child or the worker may have moved: rewind it. Callers
		// run one child at a time per opened input.
		_, _ = input.Seek(0, io.SeekStart)
		cmd.ExtraFiles = []*os.File{input}
	}
	cmd.SysProcAttr = sysProcAttr()
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := killGroup(cmd.Process.Pid); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	// If a grandchild keeps the output pipes open after the kill, stop
	// waiting for it rather than hanging the request.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// streamWriter forwards a child's stdout to a parser. The first error the
// parser returns cancels the child (whole process group) with that error as
// the cause, so a parser that has seen enough never leaves the child blocked
// on a full pipe.
type streamWriter struct {
	w      io.Writer
	cancel context.CancelCauseFunc
	mu     sync.Mutex
	err    error
}

func (s *streamWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	if _, err := s.w.Write(p); err != nil {
		s.err = err
		s.cancel(err)
		return 0, err
	}
	return len(p), nil
}

// run executes bin with args, never through a shell. The environment is
// empty except PATH, HOME, TMPDIR and LC_ALL. On context end, stdout
// overflow or an oversized output file the whole process group is killed.
func run(ctx context.Context, bin string, args []string, o runOpts) (*runResult, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	cmd := newCmd(ctx, bin, args, o.Dir, o.Input, o.Env)
	stdout := &capBuffer{max: maxStdout, onOverflow: func() { cancel(errOutputTooLarge) }}
	stderr := &capBuffer{max: maxStderr}
	cmd.Stdout = stdout
	if o.Stdout != nil {
		cmd.Stdout = &streamWriter{w: o.Stdout, cancel: cancel}
	}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			// The job's time ran out before the child could start.
			return &runResult{}, errTimeout
		}
		return &runResult{}, fmt.Errorf("%s: %w", bin, err)
	}

	stopWatch := make(chan struct{})
	var watchDone sync.WaitGroup
	if len(o.Outputs) > 0 && o.MaxOutputBytes > 0 {
		watchDone.Add(1)
		go func() {
			defer watchDone.Done()
			t := time.NewTicker(outputWatchInterval)
			defer t.Stop()
			for {
				select {
				case <-stopWatch:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					if outputsTooLarge(o.Outputs, o.MaxOutputBytes) {
						cancel(errOutputTooLarge)
						return
					}
				}
			}
		}()
	}

	err := cmd.Wait()
	close(stopWatch)
	watchDone.Wait()

	out, overflow := stdout.bytes()
	errb, _ := stderr.bytes()
	res := &runResult{Stdout: out, Stderr: errb, StdoutOverflow: overflow}

	cause := context.Cause(ctx)
	if errors.Is(cause, errOutputTooLarge) || overflow ||
		(len(o.Outputs) > 0 && o.MaxOutputBytes > 0 && outputsTooLarge(o.Outputs, o.MaxOutputBytes)) {
		return res, errOutputTooLarge
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(cause, context.DeadlineExceeded) {
				return res, errTimeout
			}
			return res, cause
		}
		return res, fmt.Errorf("%s: %w", bin, err)
	}
	return res, nil
}

// proc is a long-running child started by start.
type proc struct {
	cmd    *exec.Cmd
	cancel context.CancelCauseFunc
	stderr *capBuffer
	done   chan struct{} // closed when the child has been reaped
	err    error         // valid after done
}

// errStopped is the cancel cause of a child the worker stopped on purpose.
var errStopped = errors.New("process stopped by the worker")

// start runs bin with args in the background with the same hardening as
// run. Stdout is discarded (the child writes files); stderr is kept, capped,
// for the log. The child is killed (whole group) when ctx ends or stop is
// called; done closes once it has been reaped.
func start(ctx context.Context, bin string, args []string, dir string, input *os.File) (*proc, error) {
	return startEnv(ctx, bin, args, dir, input, nil)
}

// startEnv is start with extraEnv added to the child's environment (see
// newCmd).
func startEnv(ctx context.Context, bin string, args []string, dir string, input *os.File, extraEnv []string) (*proc, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	cmd := newCmd(ctx, bin, args, dir, input, extraEnv)
	p := &proc{cmd: cmd, cancel: cancel, stderr: &capBuffer{max: maxStderr}, done: make(chan struct{})}
	cmd.Stdout = io.Discard
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		cancel(nil)
		return nil, fmt.Errorf("%s: %w", bin, err)
	}
	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		p.err = err
		cancel(nil)
		close(p.done)
	}()
	return p, nil
}

// stop kills the child's process group and waits until it is reaped.
func (p *proc) stop() {
	p.cancel(errStopped)
	<-p.done
}

// outputsTooLarge reports whether any of files is larger than limit.
func outputsTooLarge(files []string, limit int64) bool {
	for _, f := range files {
		if fi, err := os.Lstat(f); err == nil && fi.Size() > limit {
			return true
		}
	}
	return false
}
