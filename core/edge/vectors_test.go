package edge

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

var update = flag.Bool("update", false, "rewrite the vector files in testdata from the generators")

// testKey is a fixed key for the vectors: byte i is seed+i.
func testKey(seed byte) (vault.Key, string) {
	b := make([]byte, vault.KeySize)
	for i := range b {
		b[i] = seed + byte(i)
	}
	k, _ := vault.KeyFromBytes(b)
	return k, hex.EncodeToString(b)
}

// checkVectorFile compares a generated vector set with its file in
// testdata, or rewrites the file with -update.
func checkVectorFile(t *testing.T, name string, v any) {
	t.Helper()
	want, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from what the generator makes today; run go test ./core/edge -run %s -update and review the diff", path, t.Name())
	}
}

// readVectorFile reads a vector file the way another implementation would.
func readVectorFile(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// fileKeys turns a vector file's hex keys into keys.
func fileKeys(t *testing.T, hexes map[string]string) map[string]vault.Key {
	t.Helper()
	keys := map[string]vault.Key{}
	for name, h := range hexes {
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}
		if keys[name], err = vault.KeyFromBytes(b); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// flipByte changes one byte of a base64url value's bytes.
func flipByte(t *testing.T, s string, i int) string {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	b[i] ^= 0x01
	return b64.EncodeToString(b)
}
