package edge

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// PassCheck is how a pass vector is verified (VerifyPass).
type PassCheck struct {
	EdgeID         string  `json:"edge_id"`
	EdgeKey        string  `json:"edge_key"`
	Service        Service `json:"service"`
	NowMS          int64   `json:"now_ms"`
	AccessRevision uint64  `json:"access_revision"`
}

// PassFields is a pass's content as the vectors spell it.
type PassFields struct {
	Service        Service  `json:"service"`
	Session        string   `json:"session"`
	ExpiresMS      int64    `json:"expires_ms"`
	AccessRevision uint64   `json:"access_revision"`
	AllLibraries   bool     `json:"all_libraries"`
	Libraries      []string `json:"libraries"`
	Titles         []string `json:"titles"`
}

func (f PassFields) pass() Pass {
	return Pass{Service: f.Service, Session: f.Session, Expires: f.ExpiresMS, AccessRevision: f.AccessRevision,
		Scope: Scope{AllLibraries: f.AllLibraries, Libraries: f.Libraries, Titles: f.Titles}}
}

// PassVector is one verification row of testdata/passes.json.
type PassVector struct {
	Name   string      `json:"name"`
	Pass   string      `json:"pass"`
	Check  PassCheck   `json:"check"`
	Valid  bool        `json:"valid"`
	Fields *PassFields `json:"fields,omitempty"`
}

// PassEncodeVector is a scope EncodePass must refuse.
type PassEncodeVector struct {
	Name   string     `json:"name"`
	Fields PassFields `json:"fields"`
	NowMS  int64      `json:"now_ms"`
}

// PassVectors is testdata/passes.json.
type PassVectors struct {
	About   string             `json:"about"`
	Keys    map[string]string  `json:"keys"`
	Vectors []PassVector       `json:"vectors"`
	Refused []PassEncodeVector `json:"refused_by_encode"`
}

func vecID(kind byte, i int) string {
	return fmt.Sprintf("%02x000000-0000-4000-8000-%012x", kind, i)
}

// remac sets one byte of a pass and makes its MAC valid again, to show a
// check other than the MAC refuses it.
func remac(t *testing.T, s string, key vault.Key, edgeID string, i int, v byte) string {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	b[i] = v
	aud, _ := parseUUID(edgeID)
	m, _ := mac(key, labelSearchPassMAC, b[:len(b)-MACSize], aud[:])
	copy(b[len(b)-MACSize:], m[:])
	return b64.EncodeToString(b)
}

func passVectors(t *testing.T) PassVectors {
	keys, hexes := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	exp := vecNowMS + int64(PassLife/time.Millisecond)
	scoped := PassFields{Service: Video, Session: vecSession, ExpiresMS: exp, AccessRevision: 42,
		Libraries: []string{vecID(0xa1, 1), vecID(0xa1, 2)}, Titles: []string{vecID(0xb2, 7)}}
	all := PassFields{Service: Music, Session: vecSession, ExpiresMS: exp, AccessRevision: 42, Libraries: []string{}, Titles: []string{}, AllLibraries: true}
	enc := func(f PassFields) string {
		s, err := EncodePass(f.pass(), keys["edge"], vecEdgeID, now)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	scopedP, allP := enc(scoped), enc(all)
	ticket, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: exp, AccessRevision: 42}, keys["edge"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	check := PassCheck{EdgeID: vecEdgeID, EdgeKey: "edge", Service: Video, NowMS: vecNowMS, AccessRevision: 42}
	with := func(f func(*PassCheck)) PassCheck { c := check; f(&c); return c }
	musicCheck := with(func(c *PassCheck) { c.Service = Music })

	v := []PassVector{
		{Name: "libraries and a title", Pass: scopedP, Check: check, Valid: true, Fields: &scoped},
		{Name: "every library of the service", Pass: allP, Check: musicCheck, Valid: true, Fields: &all},
		{Name: "one millisecond before expiry", Pass: scopedP, Check: with(func(c *PassCheck) { c.NowMS = exp - 1 }), Valid: true, Fields: &scoped},
		{Name: "minted under a newer access revision than the edge knows", Pass: scopedP, Check: with(func(c *PassCheck) { c.AccessRevision = 41 }), Valid: true, Fields: &scoped},
		{Name: "expired", Pass: scopedP, Check: with(func(c *PassCheck) { c.NowMS = exp })},
		{Name: "expiry 5 minutes plus the clock skew ahead of the edge's clock", Pass: scopedP, Check: with(func(c *PassCheck) { c.NowMS = vecNowMS - int64(MaxClockSkew/time.Millisecond) }), Valid: true, Fields: &scoped},
		{Name: "expiry 1 ms more than 5 minutes plus the clock skew ahead", Pass: scopedP, Check: with(func(c *PassCheck) { c.NowMS = vecNowMS - int64(MaxClockSkew/time.Millisecond) - 1 })},
		{Name: "minted under an older access revision", Pass: scopedP, Check: with(func(c *PassCheck) { c.AccessRevision = 43 })},
		{Name: "another edge, with its own key", Pass: scopedP, Check: with(func(c *PassCheck) { c.EdgeID, c.EdgeKey = vecOtherEdgeID, "other_edge" })},
		{Name: "another edge's id, with this edge's key", Pass: scopedP, Check: with(func(c *PassCheck) { c.EdgeID = vecOtherEdgeID })},
		{Name: "wrong key", Pass: scopedP, Check: with(func(c *PassCheck) { c.EdgeKey = "other_edge" })},
		{Name: "another service", Pass: scopedP, Check: musicCheck},
		{Name: "a pass for music used for video", Pass: allP, Check: check},
		{Name: "an object ticket presented as a pass", Pass: ticket, Check: check},
		{Name: "truncated", Pass: scopedP[:len(scopedP)-1], Check: check},
		{Name: "extended", Pass: scopedP + "AAAA", Check: check},
		{Name: "padded", Pass: scopedP + "=", Check: check},
		{Name: "empty", Pass: "", Check: check},
		{Name: "line feed inside", Pass: scopedP[:10] + "\n" + scopedP[10:], Check: check},
		{Name: "carriage return and line feed after", Pass: scopedP + "\r\n", Check: check},
		{Name: "line feed for the last character", Pass: scopedP[:len(scopedP)-1] + "\n", Check: check},
		{Name: "unknown flag, MAC made valid", Pass: remac(t, scopedP, keys["edge"], vecEdgeID, 2, 0x02), Check: check},
		{Name: "every-library flag with ids, MAC made valid", Pass: remac(t, scopedP, keys["edge"], vecEdgeID, 2, flagAllLibs), Check: check},
		{Name: "library count off by one, MAC made valid", Pass: remac(t, scopedP, keys["edge"], vecEdgeID, 36, 3), Check: check},
		{Name: "ids out of order, MAC made valid", Pass: remac(t, scopedP, keys["edge"], vecEdgeID, passHeadSize, 0xff), Check: check},
	}
	for _, f := range []struct {
		name string
		at   int
	}{
		{"version", 0}, {"service", 1}, {"flags", 2}, {"session", 3}, {"expiry", 26}, {"access revision", 34},
		{"library count", 36}, {"title count", 38}, {"a library id", passHeadSize + 5}, {"the title id", passHeadSize + 32 + 15},
		{"mac", passHeadSize + 48}, {"mac's last byte", passHeadSize + 48 + MACSize - 1},
	} {
		v = append(v, PassVector{Name: "changed " + f.name, Pass: flipByte(t, scopedP, f.at), Check: check})
	}

	// The largest scope that fits, and one id more.
	var many []string
	for i := range (MaxPassBytes - passFixed) / 16 {
		many = append(many, vecID(0xc3, i))
	}
	fits := PassFields{Service: Podcasts, Session: vecSession, ExpiresMS: exp, Libraries: many[:300], Titles: many[300:]}
	v = append(v, PassVector{Name: "the largest scope that fits", Pass: enc(fits), Check: with(func(c *PassCheck) { c.Service = Podcasts; c.AccessRevision = 0 }), Valid: true, Fields: &fits})
	over := fits
	over.Titles = append(append([]string{}, fits.Titles...), vecID(0xd4, 0))
	return PassVectors{
		About: "Search passes (core/edge/README.md). keys are hex; check.edge_key names one; VerifyPass with check's edge, service, access revision and time. Every vector with valid=false must fail with the same error. refused_by_encode lists inputs EncodePass must refuse.",
		Keys:  hexes, Vectors: v,
		Refused: []PassEncodeVector{
			{Name: "one id over the size limit", Fields: over, NowMS: vecNowMS},
			{Name: "every library with ids", Fields: PassFields{Service: Video, Session: vecSession, ExpiresMS: exp, AllLibraries: true, Libraries: []string{vecID(0xa1, 1)}}, NowMS: vecNowMS},
			{Name: "longer than 5 minutes", Fields: PassFields{Service: Video, Session: vecSession, ExpiresMS: exp + 1}, NowMS: vecNowMS},
			{Name: "web has no index", Fields: PassFields{Service: Web, Session: vecSession, ExpiresMS: exp}, NowMS: vecNowMS},
			{Name: "upper-case id", Fields: PassFields{Service: Video, Session: vecSession, ExpiresMS: exp, Titles: []string{strings.ToUpper(vecID(0xb2, 7))}}, NowMS: vecNowMS},
		},
	}
}

func TestPassVectorsFile(t *testing.T) {
	checkVectorFile(t, "passes.json", passVectors(t))
}

func TestPassVectors(t *testing.T) {
	var vs PassVectors
	readVectorFile(t, "passes.json", &vs)
	keys := fileKeys(t, vs.Keys)
	for _, v := range vs.Vectors {
		now := time.UnixMilli(v.Check.NowMS)
		got, err := VerifyPass(v.Pass, keys[v.Check.EdgeKey], v.Check.EdgeID, v.Check.Service, v.Check.AccessRevision, now)
		if !v.Valid {
			if err != ErrInvalid || !reflect.DeepEqual(got, Pass{}) {
				t.Errorf("%s: got %+v, %v; want ErrInvalid", v.Name, got, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", v.Name, err)
			continue
		}
		if want := v.Fields.pass(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", v.Name, got, want)
		}
		if s, err := EncodePass(v.Fields.pass(), keys[v.Check.EdgeKey], v.Check.EdgeID, time.UnixMilli(v.Fields.ExpiresMS-1)); err != nil || s != v.Pass {
			t.Errorf("%s: encodes to %.40q, %v", v.Name, s, err)
		}
		if len(v.Pass) > MaxPassTextLen {
			t.Errorf("%s: %d characters", v.Name, len(v.Pass))
		}
	}
	for _, r := range vs.Refused {
		if s, err := EncodePass(r.Fields.pass(), keys["edge"], vecEdgeID, time.UnixMilli(r.NowMS)); err == nil {
			t.Errorf("%s: encoded %.40q", r.Name, s)
		}
	}
}

// TestPassScopeIsCanonical: ids in any order, with repeats, encode to the
// one pass of the sorted set.
func TestPassScopeIsCanonical(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	p := Pass{Service: Video, Session: vecSession, Expires: vecNowMS + 1000, Scope: Scope{Libraries: []string{vecID(2, 0), vecID(1, 0), vecID(2, 0)}}}
	a, err := EncodePass(p, keys["edge"], vecEdgeID, now)
	if err != nil {
		t.Fatal(err)
	}
	p.Scope.Libraries = []string{vecID(1, 0), vecID(2, 0)}
	if b, _ := EncodePass(p, keys["edge"], vecEdgeID, now); a != b {
		t.Fatal("the same scope encodes two ways")
	}
	raw, _ := b64.DecodeString(a)
	if binary.BigEndian.Uint16(raw[35:37]) != 2 {
		t.Fatal("repeated id kept")
	}
}
