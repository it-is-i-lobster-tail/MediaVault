package edge

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	vecEdgeID      = "6f1d2c3b-4a59-4e8f-9d7c-0b1a2c3d4e5f"
	vecOtherEdgeID = "7a2e3d4c-5b6a-4f9e-8e8d-1c2b3d4e5f60"
	vecBlob        = "3e7c9a1b-5d2f-4a6e-8b0c-9d1e2f3a4b5c"
	vecSession     = "9c8b7a6d-5e4f-4321-8fed-cba987654321"
	vecNowMS       = 1797000000000 // 2026-12-10
)

// TicketCheck is how a vector is verified.
type TicketCheck struct {
	By             string `json:"by"`      // edge or core
	EdgeID         string `json:"edge_id"` // the verifier's edge, "" for a core-audience check
	EdgeKey        string `json:"edge_key"`
	NowMS          int64  `json:"now_ms"`
	AccessRevision uint64 `json:"access_revision"`
}

// TicketVector is one row of testdata/tickets.json.
type TicketVector struct {
	Name   string      `json:"name"`
	Ticket string      `json:"ticket"`
	Check  TicketCheck `json:"check"`
	Valid  bool        `json:"valid"`
	// Fields are the content a valid vector verifies to, and the input
	// that encodes to Ticket for vectors made by EncodeTicket.
	Fields *TicketFields `json:"fields,omitempty"`
}

// TicketFields is a ticket's content as the vectors spell it.
type TicketFields struct {
	Service        Service `json:"service"`
	Blob           string  `json:"blob"`
	Session        string  `json:"session"`
	Edge           string  `json:"edge"`
	ExpiresMS      int64   `json:"expires_ms"`
	AccessRevision uint64  `json:"access_revision"`
}

// TicketVectors is testdata/tickets.json.
type TicketVectors struct {
	About   string            `json:"about"`
	Keys    map[string]string `json:"keys"`
	Vectors []TicketVector    `json:"vectors"`
}

func vectorKeys() (map[string]Key, map[string]string) {
	keys, hexes := map[string]Key{}, map[string]string{}
	for name, seed := range map[string]byte{"edge": 0x10, "other_edge": 0x40, "core": 0x70, "core_second": 0xa0} {
		keys[name], hexes[name] = testKey(seed)
	}
	return keys, hexes
}

func (f TicketFields) ticket() Ticket {
	return Ticket{Service: f.Service, Blob: f.Blob, Session: f.Session, Edge: f.Edge, Expires: f.ExpiresMS, AccessRevision: f.AccessRevision}
}

func ticketVectors(t *testing.T) TicketVectors {
	keys, hexes := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	exp := vecNowMS + int64(time.Hour/time.Millisecond)
	edgeF := TicketFields{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, ExpiresMS: exp, AccessRevision: 42}
	coreF := TicketFields{Service: Music, Blob: vecBlob, Session: vecSession, ExpiresMS: exp, AccessRevision: 42}
	enc := func(f TicketFields, edgeKey string) string {
		s, err := EncodeTicket(f.ticket(), keys[edgeKey], keys["core"], now)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	edgeT, coreT := enc(edgeF, "edge"), enc(coreF, "core_second")
	byEdge := TicketCheck{By: "edge", EdgeID: vecEdgeID, EdgeKey: "edge", NowMS: vecNowMS, AccessRevision: 42}
	byCoreForEdge := TicketCheck{By: "core", EdgeID: vecEdgeID, EdgeKey: "edge", NowMS: vecNowMS, AccessRevision: 42}
	byCore := TicketCheck{By: "core", EdgeKey: "core_second", NowMS: vecNowMS, AccessRevision: 42}
	with := func(c TicketCheck, f func(*TicketCheck)) TicketCheck { f(&c); return c }
	lifeSkewMS := int64((MaxTicketLife + MaxClockSkew) / time.Millisecond)

	v := []TicketVector{
		{Name: "edge audience, checked by the edge", Ticket: edgeT, Check: byEdge, Valid: true, Fields: &edgeF},
		{Name: "edge audience, checked by the core at a miss-fetch", Ticket: edgeT, Check: byCoreForEdge, Valid: true, Fields: &edgeF},
		{Name: "core audience, checked by the core", Ticket: coreT, Check: byCore, Valid: true, Fields: &coreF},
		{Name: "core audience at an edge", Ticket: coreT, Check: byEdge},
		{Name: "edge audience at the core's object route", Ticket: edgeT, Check: byCore},
		{Name: "another edge, with its own key", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.EdgeID, c.EdgeKey = vecOtherEdgeID, "other_edge" })},
		{Name: "another edge's id, with this edge's key", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.EdgeID = vecOtherEdgeID })},
		{Name: "wrong key", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.EdgeKey = "other_edge" })},
		{Name: "wrong core key", Ticket: coreT, Check: with(byCore, func(c *TicketCheck) { c.EdgeKey = "edge" })},
		{Name: "one millisecond before expiry", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.NowMS = exp - 1 }), Valid: true, Fields: &edgeF},
		{Name: "expired", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.NowMS = exp })},
		{Name: "expiry 24 hours plus the clock skew ahead of the verifier's clock", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.NowMS = exp - lifeSkewMS }), Valid: true, Fields: &edgeF},
		{Name: "expiry 24 hours plus the clock skew ahead, at the core", Ticket: coreT, Check: with(byCore, func(c *TicketCheck) { c.NowMS = exp - lifeSkewMS }), Valid: true, Fields: &coreF},
		{Name: "expiry 1 ms more than 24 hours plus the clock skew ahead", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.NowMS = exp - lifeSkewMS - 1 })},
		{Name: "expiry 1 ms more than 24 hours plus the clock skew ahead, at the core", Ticket: coreT, Check: with(byCore, func(c *TicketCheck) { c.NowMS = exp - lifeSkewMS - 1 })},
		{Name: "minted under an older access revision", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.AccessRevision = 43 })},
		{Name: "minted under an older access revision, at the core", Ticket: coreT, Check: with(byCore, func(c *TicketCheck) { c.AccessRevision = 43 })},
		{Name: "minted under a newer access revision than the edge knows", Ticket: edgeT, Check: with(byEdge, func(c *TicketCheck) { c.AccessRevision = 41 }), Valid: true, Fields: &edgeF},
		{Name: "truncated", Ticket: edgeT[:TicketTextLen-1], Check: byEdge},
		{Name: "extended", Ticket: edgeT + "A", Check: byEdge},
		{Name: "padded", Ticket: edgeT + "==", Check: byEdge},
		{Name: "standard base64 alphabet", Ticket: strings.NewReplacer("-", "+", "_", "/").Replace(edgeT[:100]) + "+/+/+/+/+/", Check: byEdge},
		{Name: "empty", Ticket: "", Check: byEdge},
		{Name: "line feed for the last character", Ticket: edgeT[:TicketTextLen-1] + "\n", Check: byEdge},
		{Name: "line feed inside", Ticket: edgeT[:50] + "\n" + edgeT[50:], Check: byEdge},
		{Name: "carriage return and line feed after", Ticket: edgeT + "\r\n", Check: byCoreForEdge},
		{Name: "only line feeds", Ticket: strings.Repeat("\n", TicketTextLen), Check: byEdge},
	}
	for _, f := range []struct {
		name string
		at   int
	}{
		{"version", 0}, {"service", 1}, {"blob", 2}, {"session", 18}, {"expiry", 41}, {"access revision", 49}, {"edge mac", 50}, {"core mac", 81},
	} {
		v = append(v, TicketVector{Name: "changed " + f.name + ", checked by the edge", Ticket: flipByte(t, edgeT, f.at), Check: byEdge,
			// The edge cannot check the core MAC: a forged one passes there
			// and fails at the core's miss-fetch.
			Valid: f.name == "core mac", Fields: map[bool]*TicketFields{true: &edgeF}[f.name == "core mac"]})
		v = append(v, TicketVector{Name: "changed " + f.name + ", checked by the core", Ticket: flipByte(t, edgeT, f.at), Check: byCoreForEdge})
	}
	v = append(v, TicketVector{Name: "audience bit cleared", Ticket: setByte(t, edgeT, 1, 1), Check: byCore})
	return TicketVectors{
		About: "Object tickets (core/edge/README.md). keys are hex; check.edge_key names one. by=edge runs VerifyEdge, by=core VerifyCore with keys.core as the core key. Every vector with valid=false must fail with the same error.",
		Keys:  hexes, Vectors: v,
	}
}

// setByte sets one byte of a base64url value's bytes.
func setByte(t *testing.T, s string, i int, v byte) string {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	b[i] = v
	return b64.EncodeToString(b)
}

func TestTicketVectorsFile(t *testing.T) {
	checkVectorFile(t, "tickets.json", ticketVectors(t))
}

// TestTicketVectors runs every vector in the file, as another
// implementation would.
func TestTicketVectors(t *testing.T) {
	var vs TicketVectors
	readVectorFile(t, "tickets.json", &vs)
	keys := fileKeys(t, vs.Keys)
	for _, v := range vs.Vectors {
		now := time.UnixMilli(v.Check.NowMS)
		var got Ticket
		var err error
		switch v.Check.By {
		case "edge":
			got, err = VerifyEdge(v.Ticket, keys[v.Check.EdgeKey], v.Check.EdgeID, v.Check.AccessRevision, now)
		case "core":
			got, err = VerifyCore(v.Ticket, keys[v.Check.EdgeKey], keys["core"], v.Check.EdgeID, v.Check.AccessRevision, now)
		default:
			t.Fatalf("%s: by %q", v.Name, v.Check.By)
		}
		if !v.Valid {
			if err != ErrInvalid || got != (Ticket{}) {
				t.Errorf("%s: got %+v, %v; want ErrInvalid", v.Name, got, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", v.Name, err)
			continue
		}
		if want := v.Fields.ticket(); got != want {
			t.Errorf("%s: got %+v, want %+v", v.Name, got, want)
		}
		// The fields encode to the ticket, except where a vector changed
		// a byte the edge cannot check.
		if !strings.HasPrefix(v.Name, "changed ") {
			// Encoding does not depend on the clock, only its range check
			// does; the skew vectors' clocks are outside the encoder's range.
			at := time.UnixMilli(v.Fields.ExpiresMS - 1)
			if s, err := EncodeTicket(v.Fields.ticket(), keys[v.Check.EdgeKey], keys["core"], at); err != nil || s != v.Ticket {
				t.Errorf("%s: encodes to %q, %v", v.Name, s, err)
			}
		}
	}
}

func TestTicketShape(t *testing.T) {
	vs := ticketVectors(t)
	for _, v := range vs.Vectors[:3] {
		if len(v.Ticket) != TicketTextLen {
			t.Fatalf("%s: %d characters", v.Name, len(v.Ticket))
		}
		// The object URL on an objects name as long as this one stays
		// under 140 characters.
		if u := "https://objects.example/o/v1/" + v.Ticket; len(u) >= 140 {
			t.Errorf("ticket URL is %d characters", len(u))
		}
	}
}

func TestEncodeTicketRefuses(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	ok := Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000}
	if _, err := EncodeTicket(ok, keys["edge"], keys["core"], now); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Ticket){
		"web":             func(t *Ticket) { t.Service = Web },
		"unknown service": func(t *Ticket) { t.Service = "photos" },
		"upper-case blob": func(t *Ticket) { t.Blob = strings.ToUpper(t.Blob) },
		"bad session":     func(t *Ticket) { t.Session = "x" },
		"bad edge":        func(t *Ticket) { t.Edge = "edge-1" },
		"expired":         func(t *Ticket) { t.Expires = vecNowMS },
		"over 24 hours":   func(t *Ticket) { t.Expires = vecNowMS + int64(MaxTicketLife/time.Millisecond) + 1 },
	} {
		tk := ok
		mut(&tk)
		if _, err := EncodeTicket(tk, keys["edge"], keys["core"], now); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
	if _, err := EncodeTicket(ok, Key{}, keys["core"], now); err == nil {
		t.Error("encoded with a zero key")
	}
	if _, err := VerifyEdge("x", Key{}, vecEdgeID, 0, now); !errors.Is(err, ErrInvalid) {
		t.Error("verified with a zero key")
	}
}

// TestTicketMACsAreSeparated: the labels keep the two MACs apart even
// under one key, so one MAC never stands in for the other.
func TestTicketMACsAreSeparated(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	s, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Expires: vecNowMS + 1000}, keys["core"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := b64.DecodeString(s)
	if string(b[50:66]) == string(b[66:82]) {
		t.Fatal("the two MACs are equal under one key")
	}
}

func TestKeyNeverPrints(t *testing.T) {
	k, h := testKey(0x10)
	for _, s := range []string{k.String(), k.GoString()} {
		if strings.Contains(s, h[:8]) || !strings.Contains(s, "redacted") {
			t.Errorf("key prints as %q", s)
		}
	}
}
