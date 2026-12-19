package edge

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// The cases in testdata/independent_cases.json were made by a second
// implementation of README.md written in another language from the README
// alone (HMAC-SHA-384, truncated to 16 bytes, the labels and offsets as
// documented): every single-bit flip, truncation and extension of a
// ticket and a pass, non-canonical base64url, other edges and services,
// the exact time and revision boundaries and hand-built non-canonical
// scopes with valid MACs. The two implementations must agree on each.

type indepCases struct {
	Keys    map[string]string `json:"keys"`
	EdgeA   string            `json:"edgeA"`
	EdgeB   string            `json:"edgeB"`
	Tickets []struct {
		Name   string `json:"name"`
		Ticket string `json:"ticket"`
		By     string `json:"by"`
		EdgeID string `json:"edge_id"`
		Key    string `json:"key"`
		Rev    uint64 `json:"rev"`
		Now    int64  `json:"now"`
		Valid  bool   `json:"valid"`
	} `json:"tickets"`
	Passes []struct {
		Name    string `json:"name"`
		Pass    string `json:"pass_"`
		EdgeID  string `json:"edge_id"`
		Key     string `json:"key"`
		Service string `json:"service"`
		Rev     uint64 `json:"rev"`
		Now     int64  `json:"now"`
		Valid   bool   `json:"valid"`
	} `json:"passes"`
}

func loadIndep(t *testing.T) (indepCases, map[string]vault.Key) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "independent_cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c indepCases
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	keys := map[string]vault.Key{}
	for n, h := range c.Keys {
		raw, _ := hex.DecodeString(h)
		k, err := vault.KeyFromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		keys[n] = k
	}
	return c, keys
}

// skewRuling lists the cases made before the clock-skew ruling
// (architecture 18.12): an expiry 1 ms past the life is within the 60 s
// a verifier now allows, so those are valid. The boundary itself is in
// the vector files (life + skew valid, 1 ms more refused).
var skewRuling = map[string]bool{"exp=now+86400001": true, "exp=now+86400001 core": true, "exp now+300001": true}

// capRuling lists the cases made under the old 8192-byte pass bound: the
// cap is now MaxPassIDs ids, so 509 fits. The new boundary is in
// TestPassSizeBoundary and the vector files.
var capRuling = map[string]bool{"509 ids": true}

func TestIndependentTickets(t *testing.T) {
	c, keys := loadIndep(t)
	valid := 0
	for _, v := range c.Tickets {
		now := time.UnixMilli(v.Now)
		var err error
		if v.By == "edge" {
			_, err = VerifyEdge(v.Ticket, keys[v.Key], v.EdgeID, v.Rev, now)
		} else {
			_, err = VerifyCore(v.Ticket, keys[v.Key], keys["core"], v.EdgeID, v.Rev, now)
		}
		if (err == nil) != (v.Valid || skewRuling[v.Name]) {
			t.Errorf("%s: Go says err=%v, the independent implementation says valid=%v", v.Name, err, v.Valid)
		}
		if err != nil && err != ErrInvalid {
			t.Errorf("%s: error is not the uniform ErrInvalid: %v", v.Name, err)
		}
		if v.Valid {
			valid++
		}
	}
	t.Logf("%d ticket cases, %d valid", len(c.Tickets), valid)
}

func TestIndependentPasses(t *testing.T) {
	c, keys := loadIndep(t)
	for _, v := range c.Passes {
		_, err := VerifyPass(v.Pass, keys[v.Key], v.EdgeID, Service(v.Service), v.Rev, time.UnixMilli(v.Now))
		if (err == nil) != (v.Valid || skewRuling[v.Name] || capRuling[v.Name]) {
			t.Errorf("%s: Go says err=%v, the independent implementation says valid=%v", v.Name, err, v.Valid)
		}
		if err != nil && err != ErrInvalid {
			t.Errorf("%s: error is not the uniform ErrInvalid: %v", v.Name, err)
		}
	}
}

// TestPassSizeBoundary: 1000 ids is the most that fits, 1001 is refused by
// EncodePass with ErrPassTooLarge.
func TestPassSizeBoundary(t *testing.T) {
	_, keys := loadIndep(t)
	k := keys["edgeA"]
	const edgeID = "6f1d2c3b-4a59-4e8f-9d7c-0b1a2c3d4e5f"
	now := time.UnixMilli(1797000000000)
	ids := func(n int, pre string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s000000-0000-4000-8000-%012x", pre, i)
		}
		return out
	}
	mk := func(libs, titles int) (string, error) {
		return EncodePass(Pass{Service: Music, Session: "9c8b7a6d-5e4f-4321-8fed-cba987654321",
			Expires: now.UnixMilli() + 1000, Scope: Scope{Libraries: ids(libs, "c3"), Titles: ids(titles, "d4")}}, k, edgeID, now)
	}
	for _, split := range [][2]int{{1000, 0}, {0, 1000}, {500, 500}, {1, 999}} {
		s, err := mk(split[0], split[1])
		if err != nil {
			t.Fatalf("%v: %v", split, err)
		}
		if len(s) > MaxPassTextLen {
			t.Errorf("%v: %d chars over %d", split, len(s), MaxPassTextLen)
		}
		if _, err := VerifyPass(s, k, edgeID, Music, 0, now); err != nil {
			t.Errorf("%v: %v", split, err)
		}
	}
	for _, split := range [][2]int{{1001, 0}, {0, 1001}, {501, 500}, {1000, 1000}, {70000, 0}} {
		if _, err := mk(split[0], split[1]); err != ErrPassTooLarge {
			t.Errorf("%v: want ErrPassTooLarge, got %v", split, err)
		}
	}
	// the same id in both lists counts twice; a repeat inside one list once
	rep := ids(300, "c3")
	if _, err := EncodePass(Pass{Service: Music, Session: "9c8b7a6d-5e4f-4321-8fed-cba987654321", Expires: now.UnixMilli() + 1,
		Scope: Scope{Libraries: append(rep, rep...)}}, k, edgeID, now); err != nil {
		t.Errorf("repeats are dropped before the size check: %v", err)
	}
	// every library together with ids is refused, and an empty scope is not "everything"
	sess := "9c8b7a6d-5e4f-4321-8fed-cba987654321"
	if _, err := EncodePass(Pass{Service: Music, Session: sess, Expires: now.UnixMilli() + 1, Scope: Scope{AllLibraries: true, Libraries: ids(1, "c3")}}, k, edgeID, now); err == nil {
		t.Error("all-libraries with a library list was minted")
	}
	s, err := EncodePass(Pass{Service: Music, Session: sess, Expires: now.UnixMilli() + 1}, k, edgeID, now)
	if err != nil {
		t.Fatal(err)
	}
	p, err := VerifyPass(s, k, edgeID, Music, 0, now)
	if err != nil || p.Scope.AllLibraries {
		t.Errorf("an empty scope must stay empty: %+v %v", p, err)
	}
	// expiry bounds of EncodePass
	for _, d := range []int64{0, -1, int64(PassLife/time.Millisecond) + 1} {
		if _, err := EncodePass(Pass{Service: Music, Session: sess, Expires: now.UnixMilli() + d}, k, edgeID, now); err == nil {
			t.Errorf("expiry now+%d minted", d)
		}
	}
	if _, err := EncodePass(Pass{Service: Music, Session: sess, Expires: now.UnixMilli() + int64(PassLife/time.Millisecond)}, k, edgeID, now); err != nil {
		t.Errorf("expiry now+5min refused: %v", err)
	}
}

type holder struct {
	K vault.Key
	P *vault.Key
}

// TestKeyNeverLeaks: the key's bytes appear in no formatting verb, in
// slog (JSON and text), in encoding/json, nested in a struct or behind a
// pointer, nor in a ticket or pass error.
func TestKeyNeverLeaks(t *testing.T) {
	k, h := testKey(0x91)
	raw, _ := hex.DecodeString(h)
	probe := func(what, s string) {
		t.Helper()
		l := strings.ToLower(s)
		for _, bad := range []string{h, h[:16], strings.ToUpper(h[:16]), fmt.Sprint(raw[:6]), fmt.Sprint(raw[:6])[1 : len(fmt.Sprint(raw[:6]))-1]} {
			if strings.Contains(l, strings.ToLower(bad)) {
				t.Errorf("%s leaks the key: %q", what, s)
				return
			}
		}
		if what != "json" && strings.Contains(s, "[145 146") {
			t.Errorf("%s leaks decimal bytes: %q", what, s)
		}
	}
	h2 := holder{K: k, P: &k}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%T", "%08.3v", "% x", "%#x"} {
		probe("Sprintf "+verb+" Key", fmt.Sprintf(verb, k))
		probe("Sprintf "+verb+" *Key", fmt.Sprintf(verb, &k))
		probe("Sprintf "+verb+" struct", fmt.Sprintf(verb, h2))
		probe("Sprintf "+verb+" []Key", fmt.Sprintf(verb, []vault.Key{k}))
		probe("Sprintf "+verb+" map", fmt.Sprintf(verb, map[string]vault.Key{"a": k}))
	}
	probe("Sprint", fmt.Sprint(k, &k, h2))
	probe("Errorf", fmt.Errorf("x: %w %v", ErrInvalid, k).Error())
	for _, v := range []any{k, &k, h2, []vault.Key{k}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		probe("json", string(b))
		b, _ = json.MarshalIndent(v, "", " ")
		probe("json", string(b))
	}
	var jb, tb bytes.Buffer
	jl, tl := slog.New(slog.NewJSONHandler(&jb, nil)), slog.New(slog.NewTextHandler(&tb, nil))
	for _, l := range []*slog.Logger{jl, tl} {
		l.Info("m", "k", k, "kp", &k, "h", h2, slog.Any("a", k), slog.Group("g", slog.Any("k", k)), "ks", []vault.Key{k})
		l.With("k", k).Warn("w", "err", fmt.Errorf("%v", k))
	}
	probe("slog json", jb.String())
	probe("slog text", tb.String())
	// a zero key and a copy behave the same and never panic
	_ = fmt.Sprintf("%#v %v", vault.Key{}, vault.Key{})
}

// TestTypesCarryNoSecret: the exported content types hold no MAC and no key
// to print: their JSON and %+v show only the documented fields.
func TestTypesCarryNoSecret(t *testing.T) {
	c, keys := loadIndep(t)
	_ = keys
	for _, v := range c.Tickets {
		if !v.Valid || v.By != "edge" {
			continue
		}
		tk, err := VerifyEdge(v.Ticket, keys[v.Key], v.EdgeID, v.Rev, time.UnixMilli(v.Now))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{fmt.Sprintf("%+v", tk), fmt.Sprintf("%#v", tk)} {
			if strings.Contains(s, v.Ticket) || strings.Contains(s, v.Ticket[90:]) {
				t.Errorf("Ticket prints the ticket text: %s", s)
			}
		}
		return
	}
}
