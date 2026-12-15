package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, bad bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	tarball := tar.NewWriter(&buf)
	add := func(name, text string) {
		if err := tarball.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarball.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	content := `{"schemaVersion":2}`
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	if bad {
		content += "bad"
	}
	add("oci-layout", `{"imageLayoutVersion":"1.0.0"}`)
	add("blobs/sha256/"+hash, content)
	add("index.json", `{"manifests":[{"digest":"sha256:`+hash+`","mediaType":"application/vnd.oci.image.manifest.v1+json"}]}`)
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRelease(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	keys := filepath.Join(t.TempDir(), "keys")
	check(keygen(keys))
	seed, err := os.ReadFile(filepath.Join(keys, "seed"))
	check(err)
	write := func(file string, data []byte) { check(os.WriteFile(filepath.Join(dir, file), data, 0600)) }
	for _, target := range targets {
		write("neptone-"+target+".oci.tar", fixture(t, false))
	}
	write("neptone.yaml", []byte("api"))
	write("neptone.tgz", []byte("chart"))
	args := []string{"sign", dir, strings.Repeat("1", 40), strings.Repeat("2", 64), "builder.example.org/toolchain@sha256:" + strings.Repeat("a", 64), filepath.Join(keys, "public")}
	check(run(args, bytes.NewReader(seed)))
	args[0] = "verify"
	check(run(args, nil))
	reject := func(reason string) {
		t.Helper()
		if run(args, nil) == nil {
			t.Fatal("accepted", reason)
		}
	}
	for i := 2; i <= 4; i++ {
		old := args[i]
		args[i] = old[:len(old)-1] + "f"
		reject("unexpected identity")
		args[i] = old
	}
	other := filepath.Join(t.TempDir(), "other")
	check(keygen(other))
	pub := args[5]
	args[5] = filepath.Join(other, "public")
	reject("untrusted signature")
	args[5] = pub
	write("neptone.yaml", []byte("modified"))
	reject("changed contract")
	write("neptone.yaml", []byte("api"))
	write("neptone-api.oci.tar", fixture(t, true))
	reject("bad OCI blob")
	write("neptone-api.oci.tar", append(fixture(t, false), 1))
	reject("extra archive bytes")
	write("neptone-api.oci.tar", fixture(t, false))
	write(signatureName, []byte("unsigned"))
	reject("forged signature")
}
