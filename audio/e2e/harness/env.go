//go:build neptone_system

// Package harness is the system-test harness: clients for every principal
// (device, operator, console), stack control through docker compose,
// contract validation of every response, library and feed fixtures, and the
// readable failure output the scenarios share. It is built only with
// -tags neptone_system, so `go test ./...` never compiles it.
package harness

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Env describes the running system-test stack. e2e/stack.sh writes it to
// e2e/.work/stack.env (KEY=VALUE lines); the process environment overrides.
type Env struct {
	Root         string // MediaVault repository root
	Work         string // e2e/.work
	Out          string // NEPTONE_DEV_OUT: exported credentials, rendered config, tool binaries
	Artifacts    string // per-run artifacts (transcripts, reports)
	Project      string
	ImageTag     string
	ServerName   string
	APIPort      int
	EnrollPort   int
	ConsolePort  int
	ComposeExtra string
	MediaRoot    string // writable copy of the fixture libraries
	Bundles      string // writable copy of the podcast bundles
	Lab          string // lab-music and lab-hostile roots
	Feeds        string // feedhost directory
	Collector    string // collector registry and credentials
	ConfigDir    string // e2e/config
	FixtureSet   string
	Full         bool
	Soak         time.Duration
	HostUID      string
	HostGID      string
	vars         map[string]string
}

func (e *Env) Var(k string) string { return e.vars[k] }

// LoadEnv reads the stack description.
func LoadEnv() (*Env, error) {
	vars := map[string]string{}
	path := os.Getenv("E2E_STACK_ENV")
	if path == "" {
		path = filepath.Join(".work", "stack.env")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, fmt.Errorf("%s: %w (bring the stack up with `make e2e-up`)", path, e)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			vars[k] = v
		}
	}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "E2E_") || strings.HasPrefix(k, "NEPTONE_") {
			vars[k] = v
		}
	}
	num := func(k string, d int) int {
		if n, e := strconv.Atoi(vars[k]); e == nil {
			return n
		}
		return d
	}
	env := &Env{
		Root: vars["E2E_ROOT"], Work: vars["E2E_WORK"], Out: vars["NEPTONE_DEV_OUT"], Artifacts: vars["E2E_ARTIFACTS"],
		Project: vars["NEPTONE_COMPOSE_PROJECT"], ImageTag: vars["NEPTONE_IMAGE_TAG"], ServerName: vars["NEPTONE_SERVER_NAME"],
		APIPort: num("NEPTONE_API_PORT", 48543), EnrollPort: num("NEPTONE_ENROLL_PORT", 48544), ConsolePort: num("NEPTONE_CONSOLE_PORT", 48545),
		ComposeExtra: vars["NEPTONE_COMPOSE_EXTRA"], MediaRoot: vars["NEPTONE_MEDIA_ROOT"], Bundles: vars["NEPTONE_PODCAST_BUNDLES"],
		Lab: vars["E2E_LAB"], Feeds: vars["E2E_FEEDS"], Collector: vars["E2E_COLLECTOR"], ConfigDir: vars["E2E_CONFIG"],
		FixtureSet: vars["FIXTURE_SET"], Full: vars["E2E_FULL"] == "1", HostUID: vars["HOST_UID"], HostGID: vars["HOST_GID"], vars: vars,
	}
	env.Soak = 60 * time.Second
	if env.Full {
		env.Soak = 10 * time.Minute
	}
	if d, e := time.ParseDuration(vars["E2E_SOAK"]); e == nil {
		env.Soak = d
	}
	if env.ServerName == "" {
		env.ServerName = "localhost"
	}
	if env.Root == "" || env.Out == "" || env.Project == "" {
		return nil, fmt.Errorf("%s: incomplete stack description", path)
	}
	if env.Artifacts == "" {
		env.Artifacts = filepath.Join(env.Work, "artifacts")
	}
	if e = os.MkdirAll(env.Artifacts, 0o755); e != nil {
		return nil, e
	}
	return env, nil
}

// ComposeEnv is the environment docker compose needs for this stack.
func (e *Env) ComposeEnv() []string {
	out := os.Environ()
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	return out
}

// Volume is the docker volume name of a compose volume.
func (e *Env) Volume(name string) string { return e.Project + "_" + name }

// Container is the docker container name of a compose service.
func (e *Env) Container(service string) string { return e.Project + "-" + service + "-1" }
