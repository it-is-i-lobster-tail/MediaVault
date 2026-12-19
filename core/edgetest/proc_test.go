package edgetest

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// lockedBuf is a bytes.Buffer safe for a child's output copier and a
// reader at the same time.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Proc is one incarnation of a child process, its stdout and stderr
// together in Log.
type Proc struct {
	name string
	cmd  *exec.Cmd
	log  lockedBuf
	done chan struct{}
}

func startProc(name string, env []string, args ...string) (*Proc, error) {
	p := &Proc{name: name, done: make(chan struct{})}
	p.cmd = exec.Command(binPath, args...)
	p.cmd.Env = env
	p.cmd.Stdout, p.cmd.Stderr = &p.log, &p.log
	if err := start(p.cmd); err != nil {
		return nil, err
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Log is everything the process wrote so far.
func (p *Proc) Log() string { return p.log.String() }

func (p *Proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop sends SIGTERM and kills after d; it returns the exit code (-1
// when killed).
func (p *Proc) stop(d time.Duration) int {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(d):
		_ = p.cmd.Process.Kill()
		<-p.done
		return -1
	}
	return p.cmd.ProcessState.ExitCode()
}

func (p *Proc) kill() {
	if !p.exited() {
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// waitReady waits until p logs that it listens on addr and then answers
// path there with 200: the log line proves the answer is p's, not that
// of another process that took the port. It returns false when p exited
// because addr was taken; p exiting for any other reason, or not being
// ready in 30 s, fails the test with its log.
func waitReady(t *testing.T, p *Proc, addr, path string) bool {
	t.Helper()
	c := &http.Client{Timeout: 2 * time.Second}
	listening := `"addr":"` + addr + `"`
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if p.exited() {
			if l := p.Log(); strings.Contains(l, "MEDIAVAULT_LISTEN: listen tcp "+addr) && strings.Contains(l, "address already in use") {
				return false
			}
			t.Fatalf("%s exited early (%d):\n%s", p.name, p.cmd.ProcessState.ExitCode(), p.Log())
		}
		if strings.Contains(p.Log(), listening) {
			if resp, err := c.Get("http://" + addr + path); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return true
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: %s%s not ready after 30 s:\n%s", p.name, addr, path, p.Log())
	return false
}

// runOnce runs the binary to completion (a subcommand such as keys init).
func runOnce(t *testing.T, env []string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Env = env
	var out lockedBuf
	cmd.Stdout, cmd.Stderr = &out, &out
	err := start(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if err != nil {
		t.Fatalf("mediavault %v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

func baseEnv(home string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
}
