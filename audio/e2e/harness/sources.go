//go:build neptone_system

package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Fresh sources: per-source budgets (enrollment rate limits and the 15-min
// failure block, console sign-in lockouts) persist for minutes, and docker
// tends to hand a new container the lowest free address. Scenarios that
// trip those budgets therefore run their requests from a one-shot devtools
// container with a random address on the stack network, so neither the
// host's source nor a repeated run's earlier source is affected.

// StepResult is one line of `systool steps` output.
type StepResult struct {
	Step     int    `json:"step"`
	Status   int    `json:"status"`
	Code     string `json:"code"`
	Error    string `json:"error"`
	MS       int64  `json:"ms"`
	DeviceID string `json:"device_id"`
	CT       string `json:"content_type"`
	Body     string `json:"body"`
	OK       int    `json:"ok"`
}

// Step is one `systool steps` instruction (see e2e/cmd/systool).
type Step struct {
	Kind    string            `json:"kind"`
	QR      string            `json:"qr,omitempty"`
	Code    string            `json:"code,omitempty"`
	CSR     string            `json:"csr,omitempty"`
	KeyID   string            `json:"key,omitempty"`
	Repeat  int               `json:"repeat,omitempty"`
	PauseMS int               `json:"pause_ms,omitempty"`
	Method  string            `json:"method,omitempty"`
	Path    string            `json:"path,omitempty"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Count   int               `json:"count,omitempty"`
}

func (h *H) networkSubnet(t testing.TB) netip.Prefix {
	out, e := Docker(context.Background(), "network", "inspect", h.Env.Project, "-f", "{{range .IPAM.Config}}{{.Subnet}} {{end}}")
	if e != nil {
		t.Fatalf("network inspect: %v\n%s", e, out)
	}
	for _, f := range strings.Fields(out) {
		if p, e := netip.ParsePrefix(f); e == nil && p.Addr().Is4() {
			return p.Masked()
		}
	}
	t.Fatalf("no IPv4 subnet on network %s: %q", h.Env.Project, out)
	return netip.Prefix{}
}

// randomAddr picks an address in the upper half of the subnet (compose
// allocates from the bottom).
func randomAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	host := 32 - p.Bits()
	if host < 4 {
		return p.Addr()
	}
	size := uint32(1) << host
	base := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	off := size/2 + rand.Uint32N(size/2-2) + 1
	v := base + off
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// FreshSource runs args in a one-shot devtools container with a random
// address on the stack network, the stack output (credentials, tools)
// mounted read-only at /out, and stdin. It returns stdout and the address.
func (h *H) FreshSource(t testing.TB, stdin []byte, args ...string) (string, string) {
	t.Helper()
	subnet := h.networkSubnet(t)
	for attempt := 0; attempt < 5; attempt++ {
		ip := randomAddr(subnet).String()
		name := fmt.Sprintf("%s-tool-src-%s", h.Env.Project, Unique("x")[2:])
		full := []string{"run", "--rm", "-i", "--name", name, "--user", h.Env.HostUID + ":" + h.Env.HostGID,
			"--network", h.Env.Project, "--ip", ip, "-v", h.Env.Out + ":/out:ro", h.Image("devtools")}
		full = append(full, args...)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		cmd := exec.CommandContext(ctx, "docker", full...)
		var out, errb bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &out, &errb
		e := cmd.Run()
		cancel()
		if e != nil && strings.Contains(errb.String(), "Address already in use") {
			continue
		}
		if e != nil {
			t.Fatalf("fresh source %s: %v\n%s%s", ip, e, out.String(), errb.String())
		}
		h.Logf("fresh source %s ran %s", ip, strings.Join(args, " "))
		return out.String(), ip
	}
	t.Fatal("fresh source: no free address")
	return "", ""
}

// Steps runs systool steps from a fresh source and returns one result per
// executed step (repeats included) and the source address.
func (h *H) Steps(t testing.TB, steps []Step) ([]StepResult, string) {
	t.Helper()
	// The enrollment listener admits 4 new connections per second per
	// source, and every step uses a new connection: pace by default.
	for i := range steps {
		if steps[i].PauseMS == 0 {
			steps[i].PauseMS = 300
		}
	}
	in, _ := json.Marshal(steps)
	out, ip := h.FreshSource(t, in, "/out/bin/systool", "steps", "-connect", "api:8444", "-name", h.Env.ServerName,
		"-ca", "/out/server-ca.pem", "-console", "console:8445", "-console-ca", "/out/console/ca.pem",
		"-console-host", fmt.Sprintf("%s:%d", h.Env.ServerName, h.Env.ConsolePort))
	var res []StepResult
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var r StepResult
		if e := dec.Decode(&r); e != nil {
			t.Fatalf("systool steps output: %v\n%s", e, out)
		}
		res = append(res, r)
	}
	for _, r := range res {
		h.Logf("  [%s] step %d -> %d %s %s (%d ms)", ip, r.Step, r.Status, r.Code, r.Error, r.MS)
	}
	return res, ip
}
