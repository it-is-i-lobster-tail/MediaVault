package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// Fixed inputs of the key vectors.
var (
	vecRootA  = seq(0x00, 32)
	vecRootB  = seq(0x20, 32)
	vecServer = seq(0x40, 32)
	vecEdges  = []string{"0b7e2a52-3c1d-4e8f-9a6b-5c4d3e2f1a00", "0b7e2a52-3c1d-4e8f-9a6b-5c4d3e2f1a01"}
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

type keyFileVec struct {
	Name string `json:"name"`
	Text string `json:"text"`
	// Expect is ok or refused.
	Expect string `json:"expect"`
	// RootKeyIDs are the roots' ids in file order (ok cases); the first
	// is current.
	RootKeyIDs []string `json:"root_key_ids,omitempty"`
}

type edgeKeyVec struct {
	EdgeID string `json:"edge_id"`
	Key    string `json:"key"`
}

type deriveVec struct {
	Name           string `json:"name"`
	Root           string `json:"root,omitempty"`
	RootKeyID      string `json:"root_key_id,omitempty"`
	LibraryWrapKey string `json:"library_wrap_key,omitempty"`
	Server         string `json:"server,omitempty"`
	AuthCodes      string `json:"auth_codes,omitempty"`
	URLSigning     string `json:"url_signing,omitempty"`
	SyncCursor     string `json:"sync_cursor,omitempty"`
	TicketCore     string `json:"ticket_core,omitempty"`
	// TicketCoreAudience is the second core-only ticket key.
	TicketCoreAudience string       `json:"ticket_core_audience,omitempty"`
	TicketEdge         []edgeKeyVec `json:"ticket_edge,omitempty"`
}

func keyFileVecs() []keyFileVec {
	h := keyFileHeader + "\n"
	ra, rb, sv := "root "+b64(vecRootA)+"\n", "root "+b64(vecRootB)+"\n", "server "+b64(vecServer)+"\n"
	idA, idB := hex.EncodeToString(mustRootID(vecRootA)), hex.EncodeToString(mustRootID(vecRootB))
	short, long := "root "+b64(vecRootA[:31])+"\n", "root "+b64(append(seq(0, 32), 0))+"\n"
	// 43 characters whose last one carries bits beyond the 32 bytes.
	enc := b64(vecRootA)
	loose := "root " + enc[:42] + "B\n"
	ok := func(name, text string, ids ...string) keyFileVec {
		return keyFileVec{Name: name, Text: text, Expect: "ok", RootKeyIDs: ids}
	}
	bad := func(name, text string) keyFileVec { return keyFileVec{Name: name, Text: text, Expect: "refused"} }
	return []keyFileVec{
		ok("one root", h+ra+sv, idA),
		ok("two roots, the first current", h+rb+ra+sv, idB, idA),
		ok("server line first", h+sv+ra, idA),
		bad("empty", ""),
		bad("header only", h),
		bad("no header", ra+sv),
		bad("other version", "mediavault-keyfile v2\n"+ra+sv),
		bad("no root line", h+sv),
		bad("no server line", h+ra),
		bad("two server lines", h+ra+sv+sv),
		bad("unknown line type", h+ra+sv+"root-tpm2 "+b64(vecRootB)+"\n"),
		bad("bad base64", h+"root "+strings.Replace(enc, enc[:1], "+", 1)+"\n"+sv),
		bad("padding", h+"root "+base64.URLEncoding.EncodeToString(vecRootA)+"\n"+sv),
		bad("standard alphabet", h+"root "+base64.RawStdEncoding.EncodeToString(seq(0xf8, 32))+"\n"+sv),
		bad("non-canonical last character", h+loose+sv),
		bad("short key", h+short+sv),
		bad("long key", h+long+sv),
		bad("CRLF", strings.ReplaceAll(h+ra+sv, "\n", "\r\n")),
		bad("no final line feed", h+ra+strings.TrimSuffix(sv, "\n")),
		bad("empty line", h+ra+"\n"+sv),
		bad("two spaces", h+"root  "+b64(vecRootA)+"\n"+sv),
		bad("trailing space", h+"root "+b64(vecRootA)+" \n"+sv),
		bad("tab", h+"root\t"+b64(vecRootA)+"\n"+sv),
		bad("upper-case type", h+"ROOT "+b64(vecRootA)+"\n"+sv),
		bad("the same root twice", h+ra+ra+sv),
		bad("a root of zero bytes", h+"root "+b64(make([]byte, 32))+"\n"+sv),
		bad("a server secret of zero bytes", h+ra+"server "+b64(make([]byte, 32))+"\n"),
	}
}

func mustRootID(root []byte) []byte {
	k, _ := KeyFromBytes(root)
	id, err := derive(k, []byte(labelRootID), rootKeyIDSize)
	if err != nil {
		panic(err)
	}
	return id
}

func deriveVecs(t *testing.T) []deriveVec {
	t.Helper()
	var out []deriveVec
	for i, r := range [][]byte{vecRootA, vecRootB} {
		k, _ := KeyFromBytes(r)
		w, err := deriveKey(k, []byte(labelLibraryWrap))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, deriveVec{
			Name:           fmt.Sprintf("root %d", i+1),
			Root:           hex.EncodeToString(r),
			RootKeyID:      hex.EncodeToString(mustRootID(r)),
			LibraryWrapKey: hexKey(w),
		})
	}
	kr := keyringOf(t, vecServer, vecRootA)
	sv := deriveVec{Name: "server secret", Server: hex.EncodeToString(vecServer)}
	for _, p := range []struct {
		dst *string
		f   func() (Key, error)
	}{{&sv.AuthCodes, kr.AuthCodeKey}, {&sv.URLSigning, kr.URLSigningKey}, {&sv.SyncCursor, kr.SyncCursorKey}, {&sv.TicketCore, kr.CoreTicketKey}, {&sv.TicketCoreAudience, kr.CoreAudienceTicketKey}} {
		k, err := p.f()
		if err != nil {
			t.Fatal(err)
		}
		*p.dst = hexKey(k)
	}
	for _, e := range vecEdges {
		k, err := kr.EdgeTicketKey(e)
		if err != nil {
			t.Fatal(err)
		}
		sv.TicketEdge = append(sv.TicketEdge, edgeKeyVec{EdgeID: e, Key: hexKey(k)})
	}
	return append(out, sv)
}

func keyringOf(t *testing.T, server []byte, roots ...[]byte) *Keyring {
	t.Helper()
	text := keyFileHeader + "\n"
	for _, r := range roots {
		text += "root " + b64(r) + "\n"
	}
	kr, err := ParseKeyFile([]byte(text + "server " + b64(server) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func encodeVec(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

// TestVectorsKeys regenerates keyfile.json and derive.json (-update
// rewrites them), then runs the files on disk.
func TestVectorsKeys(t *testing.T) {
	files := map[string][]byte{
		"keyfile.json": encodeVec(t, vectorFile[keyFileVec]{"mediavault-keyfile v1", "ok: the text parses and its roots have root_key_ids, the first current. refused: the parser refuses the text.", keyFileVecs()}),
		"derive.json":  encodeVec(t, vectorFile[deriveVec]{"mediavault-keyfile v1", "HKDF-SHA384, empty salt. From a root key: root_key_id (16 bytes, \"MV root v1 id\") and library_wrap_key (\"MV root v1 library-wrap\"). From the server secret: \"MV server v1 \" + auth-codes, url-signing, sync-cursor, ticket-core, ticket-core-audience; ticket_edge is \"MV server v1 ticket-edge\" || 00 || lp(edge_id).", deriveVecs(t)}),
	}
	for name, b := range files {
		path := filepath.Join(vectorDir, name)
		if *update {
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		disk, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -run TestVectors -update)", err)
		}
		if !bytes.Equal(disk, b) {
			t.Errorf("%s differs from what the code produces", path)
		}
	}

	for _, v := range readVectors[keyFileVec](t, "keyfile.json") {
		kr, err := ParseKeyFile([]byte(v.Text))
		switch v.Expect {
		case "ok":
			if err != nil {
				t.Errorf("%s: %v", v.Name, err)
				continue
			}
			id := kr.RootKeyID()
			if hex.EncodeToString(id[:]) != v.RootKeyIDs[0] {
				t.Errorf("%s: current root id %x, want %s", v.Name, id, v.RootKeyIDs[0])
			}
			for _, h := range v.RootKeyIDs {
				var id [16]byte
				hex.Decode(id[:], []byte(h))
				if !kr.HasRoot(id) {
					t.Errorf("%s: root %s missing", v.Name, h)
				}
			}
		case "refused":
			if !errors.Is(err, ErrKeyFile) {
				t.Errorf("%s: got %v, want a key file error", v.Name, err)
				continue
			}
			assertNoEcho(t, v.Name, err.Error(), v.Text)
		default:
			t.Fatalf("%s: expect %q", v.Name, v.Expect)
		}
	}

	for _, v := range readVectors[deriveVec](t, "derive.json") {
		if v.Root != "" {
			r, _ := hex.DecodeString(v.Root)
			kr := keyringOf(t, vecServer, r)
			id := kr.RootKeyID()
			if hex.EncodeToString(id[:]) != v.RootKeyID || hexKey(kr.m.roots[0].wrap) != v.LibraryWrapKey {
				t.Errorf("%s: derived keys differ", v.Name)
			}
			continue
		}
		s, _ := hex.DecodeString(v.Server)
		kr := keyringOf(t, s, vecRootA)
		got := map[string]func() (Key, error){v.AuthCodes: kr.AuthCodeKey, v.URLSigning: kr.URLSigningKey, v.SyncCursor: kr.SyncCursorKey, v.TicketCore: kr.CoreTicketKey, v.TicketCoreAudience: kr.CoreAudienceTicketKey}
		for _, e := range v.TicketEdge {
			got[e.Key] = func() (Key, error) { return kr.EdgeTicketKey(e.EdgeID) }
		}
		if len(got) != 5+len(v.TicketEdge) {
			t.Errorf("%s: two sub-keys are equal", v.Name)
		}
		for want, f := range got {
			k, err := f()
			if err != nil || hexKey(k) != want {
				t.Errorf("%s: a sub-key differs from %s (%v)", v.Name, want, err)
			}
		}
	}
}

// assertNoEcho fails if msg holds any line of text other than the
// header, or any word of it besides the format's own vocabulary: an
// error may name a line number and a rule, never the line's content.
func assertNoEcho(t *testing.T, name, msg, text string) {
	t.Helper()
	for l := range strings.FieldsFuncSeq(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if l == keyFileHeader {
			continue
		}
		for _, w := range append(strings.Fields(l), l) {
			switch w {
			case "root", "server", "mediavault-keyfile", "v1":
				continue
			}
			if len(w) >= 4 && strings.Contains(msg, w) {
				t.Errorf("%s: error %q repeats the file's text", name, msg)
			}
		}
	}
}

func TestLabelsDistinct(t *testing.T) {
	infos := map[string]string{}
	add := func(what string, info []byte) {
		if prev, ok := infos[string(info)]; ok {
			t.Errorf("%s and %s share a label", what, prev)
		}
		infos[string(info)] = what
	}
	for _, l := range []string{labelRootID, labelLibraryWrap, labelAuthCodes, labelURLSigning, labelSyncCursor, labelTicketCore, labelTicketCoreAudience, labelTicketEdge} {
		add(l, []byte(l))
	}
	for _, e := range append(vecEdges, "a", "edge") {
		info, err := edgeTicketInfo(e)
		if err != nil {
			t.Fatal(err)
		}
		add("edge "+e, info)
	}
	for _, e := range []string{"", "has space", strings.Repeat("x", 256), "é"} {
		if _, err := edgeTicketInfo(e); err == nil {
			t.Errorf("edge id %q accepted", e)
		}
	}

	// And the keys themselves: every key derived from one secret, used as
	// both the root and the server secret, differs from every other.
	kr := keyringOf(t, vecServer, vecServer)
	seen := map[string]string{hexKey(kr.m.roots[0].wrap): "library wrap"}
	for name, f := range map[string]func() (Key, error){
		"auth codes": kr.AuthCodeKey, "url signing": kr.URLSigningKey, "sync cursor": kr.SyncCursorKey, "core ticket": kr.CoreTicketKey, "core-audience ticket": kr.CoreAudienceTicketKey,
		"edge 0": func() (Key, error) { return kr.EdgeTicketKey(vecEdges[0]) },
		"edge 1": func() (Key, error) { return kr.EdgeTicketKey(vecEdges[1]) },
	} {
		k, err := f()
		if err != nil {
			t.Fatal(err)
		}
		if prev, ok := seen[hexKey(k)]; ok {
			t.Errorf("%s equals %s", name, prev)
		}
		seen[hexKey(k)] = name
	}
}

func TestGenerateKeyFile(t *testing.T) {
	a, b := GenerateKeyFile(), GenerateKeyFile()
	if bytes.Equal(a, b) {
		t.Fatal("two key files are equal")
	}
	ka, err := ParseKeyFile(a)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := ParseKeyFile(b)
	if err != nil {
		t.Fatal(err)
	}
	if ka.RootKeyID() == kb.RootKeyID() {
		t.Fatal("two key files share a root")
	}
	if n := bytes.Count(a, []byte("\n")); n != 3 {
		t.Fatalf("%d lines, want 3", n)
	}
}

func TestLibraryKeyAcrossRotation(t *testing.T) {
	lib := [16]byte{1, 2, 3}
	kek := NewKey()
	old := keyringOf(t, vecServer, vecRootA)
	w, id, err := old.WrapLibraryKey(kek, lib, 3)
	if err != nil {
		t.Fatal(err)
	}
	if id != old.RootKeyID() {
		t.Fatal("wrap does not name the current root")
	}
	// After a new root is added in front, the old wrap still opens and new
	// wraps name the new root.
	rotated := keyringOf(t, vecServer, vecRootB, vecRootA)
	got, err := rotated.UnwrapLibraryKey(w[:], lib, 3, id)
	if err != nil || !got.equal(kek) {
		t.Fatalf("unwrap after rotation: %v", err)
	}
	if _, id2, _ := rotated.WrapLibraryKey(kek, lib, 3); id2 == id {
		t.Fatal("new wrap names the old root")
	}
	if _, err := rotated.UnwrapLibraryKey(w[:], lib, 4, id); !errors.Is(err, ErrAuth) {
		t.Fatalf("other generation: %v", err)
	}
	// Once the old root is dropped, its wraps are an unknown root.
	dropped := keyringOf(t, vecServer, vecRootB)
	if _, err := dropped.UnwrapLibraryKey(w[:], lib, 3, id); !errors.Is(err, ErrUnknownRoot) {
		t.Fatalf("dropped root: %v", err)
	}
}

// TestKeyringNeverPrinted is TestKeyNeverPrinted for the keyring and the
// keys it derives: the key file's keys and everything derived from them,
// in every verb, slog and JSON, and in errors.
func TestKeyringNeverPrinted(t *testing.T) {
	rootA, rootB, server := seq(0xa0, 32), seq(0xc0, 32), seq(0xe0, 32)
	kr := keyringOf(t, server, rootA, rootB)
	var needles [][]byte
	var derived []Key
	for _, f := range []func() (Key, error){kr.AuthCodeKey, kr.URLSigningKey, kr.SyncCursorKey, kr.CoreTicketKey, kr.CoreAudienceTicketKey,
		func() (Key, error) { return kr.EdgeTicketKey(vecEdges[0]) }} {
		k, err := f()
		if err != nil {
			t.Fatal(err)
		}
		derived = append(derived, k)
	}
	for _, k := range append([]Key{kr.m.server, kr.m.roots[0].wrap, kr.m.roots[1].wrap}, derived...) {
		needles = append(needles, bytes.Clone(k.raw()[:]))
	}
	needles = append(needles, rootA, rootB, server)
	_, unwrapErr := kr.UnwrapLibraryKey(make([]byte, WrappedKeySize), [16]byte{}, 1, [16]byte{9})
	text := keyFileHeader + "\nroot " + b64(rootA) + "\nserver " + b64(server) + "\nserver " + b64(server) + "\n"
	_, parseErr := ParseKeyFile([]byte(text))
	secrettest.NeverPrinted(t, "*Keyring", kr, needles...)
	secrettest.NeverPrinted(t, "Keyring", *kr, needles...)
	secrettest.NeverPrinted(t, "derived keys", derived, needles...)
	secrettest.NeverPrinted(t, "unwrap error", unwrapErr, needles...)
	secrettest.NeverPrinted(t, "parse error", parseErr, needles...)
}

func writeKeyFile(t *testing.T, dir string, mode os.FileMode, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, "keys")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadKeyFile(t *testing.T) {
	good := GenerateKeyFile()
	for _, mode := range []os.FileMode{0o600, 0o400, 0o640, 0o440} {
		if _, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), mode, good)); err != nil {
			t.Errorf("mode %04o: %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o620, 0o660, 0o604, 0o644, 0o602, 0o601, 0o606, 0o666, 0o642, 0o610, 0o750, 0o700, 0o650} {
		_, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), mode, good))
		if !errors.Is(err, ErrKeyFile) {
			t.Errorf("mode %04o: got %v, want a refusal", mode, err)
		}
	}

	dir := t.TempDir()
	if _, err := LoadKeyFile(dir); !errors.Is(err, ErrKeyFile) {
		t.Errorf("a directory: %v", err)
	}
	if _, err := LoadKeyFile(filepath.Join(dir, "missing")); !errors.Is(err, ErrKeyFile) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	big := append(bytes.Clone(good), bytes.Repeat([]byte("#"), MaxKeyFileSize)...)
	if _, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), 0o600, big)); !errors.Is(err, ErrKeyFile) {
		t.Errorf("over 64 KiB: %v", err)
	}
	if _, err := ParseKeyFile(append(bytes.Clone(good), bytes.Repeat([]byte("#\n"), MaxKeyFileSize/2)...)); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Errorf("parse over 64 KiB: %v", err)
	}

	// A symbolic link is followed (a mounted Secret is one); the mode
	// checked is the target's.
	target := writeKeyFile(t, t.TempDir(), 0o600, good)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(link); err != nil {
		t.Errorf("link: %v", err)
	}
	if err := os.Chmod(target, 0o604); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(link); !errors.Is(err, ErrKeyFile) {
		t.Errorf("link to a 0604 file: %v", err)
	}

	// A bad file's error never holds its bytes.
	bad := append(bytes.Clone(good), "server x\n"...)
	_, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), 0o600, bad))
	if err == nil {
		t.Fatal("bad file loaded")
	}
	assertNoEcho(t, "load", err.Error(), string(bad))
}

func TestLoadKeyFileOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give the file to another user")
	}
	p := writeKeyFile(t, t.TempDir(), 0o440, GenerateKeyFile())
	// Root's own file, as a mounted Secret is.
	if _, err := LoadKeyFile(p); err != nil {
		t.Fatalf("root's file: %v", err)
	}
	if err := os.Chown(p, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(p); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("another user's file: %v", err)
	}
}

// TestWriteBase64URL: the written text is the key's bytes, so the edge
// rebuilds the very key the core derived; an unset key writes nothing.
func TestWriteBase64URL(t *testing.T) {
	k, err := KeyFromBytes(seq(0x61, 32))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := k.WriteBase64URL(&b); err != nil {
		t.Fatal(err)
	}
	if b.String() != b64(seq(0x61, 32)) {
		t.Fatal("the written text is not the key's bytes in base64url")
	}
	b.Reset()
	if err := (Key{}).WriteBase64URL(&b); err == nil || b.Len() != 0 {
		t.Fatal("an unset key was written")
	}
}

// TestWriteBase64URLNeverPrinted: what the method returns, and the key
// after it wrote, print none of the key's bytes.
func TestWriteBase64URLNeverPrinted(t *testing.T) {
	raw := seq(0x71, 32)
	k, err := KeyFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	needles := keyBytesAndPads(k)
	var b bytes.Buffer
	secrettest.NeverPrinted(t, "WriteBase64URL result", k.WriteBase64URL(&b), needles...)
	secrettest.NeverPrinted(t, "key after WriteBase64URL", k, needles...)
	secrettest.NeverPrinted(t, "WriteBase64URL of an unset key", (Key{}).WriteBase64URL(&b), needles...)
	secrettest.NeverPrinted(t, "WriteBase64URL to a failing writer", k.WriteBase64URL(failingWriter{}), needles...)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
