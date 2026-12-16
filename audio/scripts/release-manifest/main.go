// Command release-manifest signs or verifies a fixed set of production artifacts.
// Use a separately obtained public key and independently reviewed revisions.
package main

import (
	"archive/tar"
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const manifestName = "release.json"
const signatureName = "release.sig"

var options = &mldsa.Options{Context: "NeptoneD release manifest v1"}
var commit = regexp.MustCompile(`^[a-f0-9]{40}([a-f0-9]{24})?$`)
var builderRef = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$`)
var targets = []string{"api", "api-postgres", "indexer", "podcast-indexer", "podcast-collector", "console"}

type manifest struct {
	Format  string            `json:"format"`
	Backend string            `json:"neptoned"`
	Client  string            `json:"neptone"`
	Builder string            `json:"builder"`
	Files   map[string]string `json:"files"`
	Images  map[string]string `json:"oci_manifests"`
}

// Each archive is a single-image OCI layout. Bind the image manifest digest
// (for registry promotion) independently of the transport archive digest.
func imageDigest(src io.Reader) (string, error) {
	t := tar.NewReader(src)
	blobs := map[string]bool{}
	var index struct {
		Manifests []struct {
			Digest    string `json:"digest"`
			MediaType string `json:"mediaType"`
		} `json:"manifests"`
	}
	for {
		h, e := t.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return "", errors.New("unexpected OCI layout entry")
		}
		name := strings.TrimPrefix(h.Name, "./")
		switch {
		case name == "index.json":
			if index.Manifests != nil || h.Size > 1<<20 {
				return "", errors.New("invalid OCI index")
			}
			data, e := io.ReadAll(t)
			if e != nil || json.Unmarshal(data, &index) != nil || len(index.Manifests) != 1 {
				return "", errors.New("expected single-image OCI index")
			}
		case strings.HasPrefix(name, "blobs/sha256/"):
			hash := sha256.New()
			if _, e := io.Copy(hash, t); e != nil {
				return "", e
			}
			digest := fmt.Sprintf("%x", hash.Sum(nil))
			if name != "blobs/sha256/"+digest || blobs["sha256:"+digest] {
				return "", errors.New("invalid OCI blob")
			}
			blobs["sha256:"+digest] = true
		case name != "oci-layout":
			return "", errors.New("unexpected OCI file")
		}
	}
	if len(index.Manifests) != 1 || index.Manifests[0].MediaType != "application/vnd.oci.image.manifest.v1+json" || !blobs[index.Manifests[0].Digest] {
		return "", errors.New("missing OCI image manifest")
	}
	return index.Manifests[0].Digest, nil
}

func hashFile(path string, image bool) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	hash := sha256.New()
	reader := io.TeeReader(f, hash)
	var digest string
	if image {
		digest, err = imageDigest(reader)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", path, err)
		}
	}
	// Hash trailing bytes too, including OCI tar padding.
	if _, err = io.Copy(io.Discard, reader); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("sha256:%x", hash.Sum(nil)), digest, nil
}

func describe(dir, backend, client, builder string, signed bool) ([]byte, error) {
	if !commit.MatchString(backend) || !commit.MatchString(client) || !builderRef.MatchString(builder) {
		return nil, errors.New("full revisions and a digest-pinned builder required")
	}
	m := manifest{"neptoned-release-v1", backend, client, builder, map[string]string{}, map[string]string{}}
	files := map[string]string{"neptone.yaml": "", "neptone.tgz": ""}
	for _, target := range targets {
		files["neptone-"+target+".oci.tar"] = "neptone-" + target
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	expected := len(files)
	if signed {
		expected += 2
	}
	if len(entries) != expected {
		return nil, errors.New("unexpected number of release files")
	}
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, fmt.Errorf("invalid file %q", name)
		}
		if signed && (name == manifestName || name == signatureName) {
			continue
		}
		image, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("unexpected release file %q", name)
		}
		hash, digest, err := hashFile(filepath.Join(dir, name), image != "")
		if err != nil {
			return nil, err
		}
		m.Files[name] = hash
		if image != "" {
			m.Images[image] = digest
		}
	}
	return json.MarshalIndent(m, "", "  ")
}

func keygen(dir string) error {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for name, b := range map[string][]byte{"seed": key.Bytes(), "public": key.PublicKey().Bytes()} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(base64.StdEncoding.EncodeToString(b)+"\n"), 0600); err != nil {
			return err
		}
	}
	return nil
}

func run(args []string, seed io.Reader) error {
	if len(args) == 2 && args[0] == "keygen" {
		return keygen(args[1])
	}
	if len(args) != 6 || (args[0] != "sign" && args[0] != "verify") {
		return errors.New("usage: release-manifest keygen NEW_DIR | (sign|verify) DIR BACKEND_SHA CLIENT_SHA BUILDER PUBLIC_KEY_FILE")
	}
	dir := args[1]
	pub, err := os.ReadFile(args[5])
	if err != nil {
		return err
	}
	pkBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(pub)))
	if err != nil {
		return err
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pkBytes)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, manifestName)
	signature := filepath.Join(dir, signatureName)
	if args[0] == "sign" {
		msg, err := describe(dir, args[2], args[3], args[4], false)
		if err != nil {
			return err
		}
		encoded, err := io.ReadAll(io.LimitReader(seed, 128))
		if err != nil {
			return err
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
		clear(encoded)
		if err != nil {
			return errors.New("invalid seed encoding")
		}
		sk, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), raw)
		clear(raw)
		if err != nil || !sk.PublicKey().Equal(pk) {
			return errors.New("signing key does not match trusted public key")
		}
		sig, err := sk.Sign(nil, msg, options)
		if err != nil {
			return err
		}
		if err = os.WriteFile(path, msg, 0644); err != nil {
			return err
		}
		return os.WriteFile(signature, sig, 0644)
	}
	for _, file := range []string{path, signature} {
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
			return errors.New("missing or invalid signed metadata")
		}
	}
	msg, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(signature)
	if err != nil {
		return err
	}
	if err = mldsa.Verify(pk, msg, sig, options); err != nil {
		return errors.New("release signature rejected")
	}
	expected, err := describe(dir, args[2], args[3], args[4], true)
	if err != nil {
		return err
	}
	if !bytes.Equal(msg, expected) {
		return errors.New("unexpected revision, builder or artifact digest")
	}
	fmt.Println(string(msg))
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
