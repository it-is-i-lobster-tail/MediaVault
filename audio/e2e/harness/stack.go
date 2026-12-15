//go:build neptone_system

package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"time"
)

// Compose runs docker compose for this stack and returns combined output.
func (s *Suite) Compose(ctx context.Context, args ...string) (string, error) {
	full := []string{"compose", "--project-name", s.Env.Project, "-f", "compose.yaml"}
	for _, f := range strings.Fields(s.Env.ComposeExtra) {
		full = append(full, "-f", f)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Dir = filepath.Join(s.Env.Root, "audio", "deploy", "compose")
	cmd.Env = s.Env.ComposeEnv()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	e := cmd.Run()
	return out.String(), e
}

// MustCompose runs docker compose and fails the test on error.
func (h *H) MustCompose(timeout time.Duration, args ...string) string {
	h.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, e := h.Compose(ctx, args...)
	h.WriteArtifact("compose-"+sanitize(strings.Join(args, "_"))+".log", []byte(out))
	if e != nil {
		h.T.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), e, tail(out, 40))
	}
	return out
}

// Docker runs a docker CLI command.
func Docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	e := cmd.Run()
	return out.String(), e
}

// Scan runs the networkless catalog indexer once (serialized).
func (h *H) Scan() {
	h.T.Helper()
	h.ScanMu.Lock()
	defer h.ScanMu.Unlock()
	h.Step("catalog scan (neptone-indexer)")
	h.MustCompose(5*time.Minute, "run", "--rm", "--no-deps", "-T", "indexer")
}

// PodcastOffline publishes the offline bundles and inspects staging.
func (h *H) PodcastOffline() {
	h.T.Helper()
	h.PodcastMu.Lock()
	defer h.PodcastMu.Unlock()
	h.MustCompose(3*time.Minute, "run", "--rm", "--no-deps", "-T", "podcast-publish")
	h.MustCompose(3*time.Minute, "run", "--rm", "--no-deps", "-T", "podcast-indexer")
}

// Restart restarts a long-running service and waits for health.
func (h *H) Restart(service string) {
	h.T.Helper()
	h.Step("restart " + service)
	h.MustCompose(2*time.Minute, "restart", service)
	h.WaitHealthy(service, 2*time.Minute)
}

// Kill sends SIGKILL to a service's container.
func (h *H) Kill(service string) {
	h.T.Helper()
	h.Step("kill -9 " + service)
	h.MustCompose(time.Minute, "kill", "-s", "KILL", service)
}

// Stop stops a service (SIGTERM, grace period).
func (h *H) Stop(service string) {
	h.T.Helper()
	h.Step("stop " + service)
	h.MustCompose(2*time.Minute, "stop", service)
}

// Start starts a stopped service and waits for health.
func (h *H) Start(service string) {
	h.T.Helper()
	h.Step("start " + service)
	h.MustCompose(2*time.Minute, "up", "-d", "--no-deps", service)
	h.WaitHealthy(service, 2*time.Minute)
}

// WaitHealthy waits for the container's health check, then (for the API)
// for a strict-mTLS request over the published port.
func (h *H) WaitHealthy(service string, timeout time.Duration) {
	h.T.Helper()
	deadline := time.Now().Add(timeout)
	name := h.Env.Container(service)
	for {
		out, _ := Docker(context.Background(), "inspect", "-f", "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", name)
		out = strings.TrimSpace(out)
		if out == "running healthy" || out == "running none" {
			break
		}
		if time.Now().After(deadline) {
			h.T.Fatalf("%s not healthy after %s: %s", service, timeout, out)
		}
		time.Sleep(time.Second)
	}
	if service == "api" {
		Eventually(h.T, time.Until(deadline)+10*time.Second, "API reachable on the published port", func() bool {
			r := h.Op.Get(h.T, "/v1/admin/status", Quiet(), Timeout(5*time.Second))
			return r.Status == 200
		})
	}
}

// ServiceLogs returns a service's logs (stdout and stderr).
func (h *H) ServiceLogs(service string, since time.Time) string {
	args := []string{"logs", "--timestamps"}
	if !since.IsZero() {
		args = append(args, "--since", since.UTC().Format(time.RFC3339))
	}
	out, _ := Docker(context.Background(), append(args, h.Env.Container(service))...)
	return out
}

// LogEvents parses the API's JSON log lines since a time.
func (h *H) LogEvents(service string, since time.Time) []M {
	var out []M
	for _, line := range strings.Split(h.ServiceLogs(service, since), "\n") {
		if i := strings.Index(line, "{"); i >= 0 {
			var m map[string]any
			if json.Unmarshal([]byte(line[i:]), &m) == nil {
				out = append(out, M(m))
			}
		}
	}
	return out
}

// ProbeExec runs a command in a probe container (probe-a or probe-b) on the
// stack network and returns stdout+stderr and the exit code.
func (h *H) ProbeExec(probe string, args ...string) (string, int) {
	h.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", h.Env.Container(probe)}, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	e := cmd.Run()
	code := 0
	if e != nil {
		if x, ok := e.(*exec.ExitError); ok {
			code = x.ExitCode()
		} else {
			h.T.Fatalf("docker exec %s: %v", probe, e)
		}
	}
	return out.String(), code
}

// Tool runs a one-shot container (named neptone-systest-tool-*) and returns
// output and exit code. mounts are docker -v specs.
func (h *H) Tool(image string, network string, mounts []string, args ...string) (string, int) {
	h.T.Helper()
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("x")[2:])
	full := []string{"run", "--rm", "--name", name, "--user", h.Env.HostUID + ":" + h.Env.HostGID}
	if network == "" {
		network = "none"
	}
	full = append(full, "--network", network)
	for _, m := range mounts {
		full = append(full, "-v", m)
	}
	full = append(full, image)
	full = append(full, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", full...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	e := cmd.Run()
	code := 0
	if e != nil {
		if x, ok := e.(*exec.ExitError); ok {
			code = x.ExitCode()
		} else {
			h.T.Fatalf("docker run %s: %v", image, e)
		}
	}
	return out.String(), code
}

// Image is the stack image for a component (api, devtools, toolbox, ...).
func (h *H) Image(component string) string { return "neptone-" + component + ":" + h.Env.ImageTag }

// Systool runs e2e/cmd/systool in a devtools container as root with the
// PKI volume read-only and (rw) the API TLS volume, for operator-side PKI
// work: minting test certificates, rotating server or issuing material.
func (h *H) Systool(args ...string) string {
	h.T.Helper()
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("pki")[4:])
	full := []string{"run", "--rm", "--name", name, "--user", "0:0", "--network", "none",
		"-v", h.Env.Volume("pki") + ":/pki:ro", "-v", h.Env.Volume("tls") + ":/tls",
		"-v", h.Env.Out + ":/out", h.Image("devtools"), "/out/bin/systool"}
	full = append(full, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, e := Docker(ctx, full...)
	if e != nil {
		h.T.Fatalf("systool %s: %v\n%s", strings.Join(args, " "), e, out)
	}
	return out
}

// Top returns `docker top` of a service container.
func (h *H) Top(service string) string {
	out, _ := Docker(context.Background(), "top", h.Env.Container(service))
	return out
}

// Stats returns memory usage in bytes of a service container.
func (h *H) MemoryBytes(service string) int64 {
	out, e := Docker(context.Background(), "stats", "--no-stream", "--format", "{{.MemUsage}}", h.Env.Container(service))
	if e != nil {
		return -1
	}
	used, _, _ := strings.Cut(strings.TrimSpace(out), "/")
	return parseSize(strings.TrimSpace(used))
}

func parseSize(s string) int64 {
	units := []struct {
		suffix string
		mult   float64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}, {"B", 1}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			var f float64
			fmt.Sscanf(strings.TrimSuffix(s, u.suffix), "%g", &f)
			return int64(f * u.mult)
		}
	}
	return -1
}

func sanitize(s string) string {
	r := strings.NewReplacer("/", "_", " ", "_", ":", "_")
	s = r.Replace(s)
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ReadVolumeFile reads a file from a named compose volume.
func (h *H) ReadVolumeFile(volume, path string) ([]byte, error) {
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("rv")[3:])
	out, e := Docker(context.Background(), "run", "--rm", "--name", name, "--user", "0:0", "--network", "none", "-v", h.Env.Volume(volume)+":/v:ro", h.Image("devtools"), "cat", "/v/"+path)
	if e != nil {
		return nil, fmt.Errorf("%v: %s", e, out)
	}
	return []byte(out), nil
}

// VolumeShell runs a shell snippet as root with a volume mounted at /v.
func (h *H) VolumeShell(volume string, readOnly bool, script string) (string, error) {
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("vs")[3:])
	spec := h.Env.Volume(volume) + ":/v"
	if readOnly {
		spec += ":ro"
	}
	return Docker(context.Background(), "run", "--rm", "--name", name, "--user", "0:0", "--network", "none", "-v", spec, h.Image("devtools"), "bash", "-c", script)
}

// VolumesShell runs a shell snippet as root with several volumes mounted:
// mounts maps a compose volume name (state, backup, ...) or an absolute host
// path to a mount point; a mount point ending in ":ro" is read-only.
func (h *H) VolumesShell(mounts map[string]string, script string) (string, error) {
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("vm")[3:])
	args := []string{"run", "--rm", "--name", name, "--user", "0:0", "--network", "none"}
	for vol, at := range mounts {
		src := vol
		if !strings.HasPrefix(vol, "/") {
			src = h.Env.Volume(vol)
		}
		args = append(args, "-v", src+":"+at)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return Docker(ctx, append(args, h.Image("devtools"), "bash", "-euo", "pipefail", "-c", script)...)
}

// ProcStat reports the open file descriptors and OS threads of PID 1 in a
// service container (read from a sidecar sharing its PID namespace, as the
// same user, so the image needs no shell). -1 when unavailable.
func (h *H) ProcStat(service string) (fds, threads int) {
	name := fmt.Sprintf("%s-tool-%s", h.Env.Project, Unique("ps")[3:])
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, e := Docker(ctx, "run", "--rm", "--name", name, "--network", "none", "--user", "65532:65532",
		"--pid", "container:"+h.Env.Container(service), h.Image("devtools"),
		"bash", "-c", "ls /proc/1/fd | wc -l; awk '/^Threads:/{print $2}' /proc/1/status")
	f := strings.Fields(out)
	if e != nil || len(f) != 2 {
		h.Logf("proc stat of %s unavailable: %v %s", service, e, strings.TrimSpace(out))
		return -1, -1
	}
	fmt.Sscan(f[0], &fds)
	fmt.Sscan(f[1], &threads)
	return fds, threads
}

// Processes counts processes in a service container whose command line
// contains substr (docker top).
func (h *H) Processes(service, substr string) int {
	n := 0
	for _, l := range strings.Split(h.Top(service), "\n")[1:] {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}
