package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the real build script and manifest commands without a Docker
// daemon, registry, user configuration, persistent key or external network.
func TestOfflineRelease(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "src")
	bin := filepath.Join(root, "bin")
	out := filepath.Join(root, "candidate")
	keys := filepath.Join(root, "keys")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string, data []byte) {
		t.Helper()
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, data, 0700))
	}
	script, err := os.ReadFile("../release-build.sh")
	check(err)
	write(filepath.Join(checkout, "audio/scripts/release-build.sh"), script)
	write(filepath.Join(checkout, "audio/scripts/fetch-ffmpeg-source.sh"), []byte("#!/bin/sh\nexit 0\n"))
	write(filepath.Join(checkout, "audio/api/neptone.yaml"), []byte("test contract"))
	write(filepath.Join(checkout, "audio/deploy/helm/neptone/Chart.yaml"), []byte("name: neptone"))
	write(filepath.Join(root, "image.tar"), fixture(t, false))
	write(filepath.Join(bin, "docker"), []byte(`#!/bin/bash
set -eu
[[ $1 == buildx && $2 == build && $3 == --load ]]
echo "$*" >> "$HOME/builds"
`))
	write(filepath.Join(bin, "skopeo"), []byte(`#!/bin/bash
set -eu
case $1 in
 copy)
   [[ $2 == --format && $3 == oci && $4 == docker-daemon:neptone-* && $5 == oci-archive:* ]]
   cp "$HOME/image.tar" "${5#oci-archive:}"
   ;;
 inspect) [[ $2 == --raw && -s ${3#oci-archive:} ]] ;;
 *) exit 1 ;;
esac
`))
	builder := "builder.test/linux@sha256:" + strings.Repeat("a", 64)
	var sha string
	command := func(argv ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
		cmd.Dir = checkout
		cmd.Env = []string{"HOME=" + root, "PATH=" + bin + ":" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "NEPTONE_SOURCE_REVISION=" + sha, "NEPTONE_RELEASE_BUILDER=" + builder}
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", argv[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	command("git", "init", "-q")
	command("git", "add", "--", "audio")
	command("git", "-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture")
	sha = command("git", "rev-parse", "HEAD")
	command("bash", "audio/scripts/release-build.sh", out)
	b, err := os.ReadFile(filepath.Join(root, "builds"))
	check(err)
	builds := string(b)
	if strings.Count(builds, "--platform linux/amd64") != 7 ||
		!strings.Contains(builds, "--target ffmpeg") ||
		!strings.Contains(builds, "--file audio/deploy/images/Dockerfile.postgres18 --target api") ||
		!strings.Contains(builds, "--build-arg FFMPEG_IMAGE=neptone-ffmpeg:"+sha) ||
		!strings.Contains(builds, "--tag neptone-api-postgres:"+sha) {
		t.Fatal(builds)
	}
	check(run([]string{"keygen", keys}, nil))
	seed, err := os.ReadFile(filepath.Join(keys, "seed"))
	check(err)
	args := []string{"sign", out, sha, strings.Repeat("1", 40), builder, filepath.Join(keys, "public")}
	check(run(args, bytes.NewReader(seed)))
	args[0] = "verify"
	check(run(args, nil))
	b, err = os.ReadFile(filepath.Join(out, manifestName))
	check(err)
	var m manifest
	check(json.Unmarshal(b, &m))
	if len(m.Images) != 6 || m.Images["neptone-api-postgres"] == "" || len(m.Files) != 8 {
		t.Fatal("incomplete candidate")
	}
}
