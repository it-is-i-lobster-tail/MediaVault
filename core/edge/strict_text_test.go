package edge

import (
	"strings"
	"testing"
	"time"
)

// TestTicketClassOfMalformedText: a ticket-length string that is not the
// alphabet (Go's decoder skips CR and LF, so 110 newlines decode to no
// bytes at all) names no service and does not panic.
func TestTicketClassOfMalformedText(t *testing.T) {
	keys, _ := vectorKeys()
	good, err := EncodeTicket(Ticket{Service: Music, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000},
		keys["edge"], keys["core"], time.UnixMilli(vecNowMS))
	if err != nil {
		t.Fatal(err)
	}
	if c := ServiceOf("GET", "/o/v1/"+good, nil); c != ClassMusic {
		t.Fatalf("a good ticket: %q", c)
	}
	for name, tk := range map[string]string{
		"all newlines":           strings.Repeat("\n", TicketTextLen),
		"one byte":               strings.Repeat("\n", TicketTextLen-2) + "AQ",
		"CR":                     strings.Repeat("\r", TicketTextLen),
		"CRLF":                   strings.Repeat("\r\n", TicketTextLen/2),
		"newline for the last":   good[:TicketTextLen-1] + "\n",
		"newline inside, short":  good[:50] + "\n" + good[51:],
		"newline inside, longer": good[:50] + "\n" + good[50:TicketTextLen-1],
		"space":                  good[:TicketTextLen-1] + " ",
		"tab":                    good[:TicketTextLen-1] + "\t",
		"NUL":                    good[:TicketTextLen-1] + "\x00",
		"padding":                good[:TicketTextLen-2] + "==",
		"standard alphabet":      strings.Repeat("+", TicketTextLen),
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: ServiceOf panics: %v", name, r)
				}
			}()
			if c := ServiceOf("GET", "/o/v1/"+tk, nil); c != ClassNone {
				t.Errorf("%s: %q", name, c)
			}
		}()
	}
}

// TestTicketWhitespaceRefused: a valid ticket with CR or LF added anywhere
// is refused by both verifiers.
func TestTicketWhitespaceRefused(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	tk, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000},
		keys["edge"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{"\n", "\r", "\r\n"} {
		for _, pos := range []int{0, 10, len(tk)} {
			s := tk[:pos] + ws + tk[pos:]
			if _, err := VerifyEdge(s, keys["edge"], vecEdgeID, 0, now); err != ErrInvalid {
				t.Errorf("edge: %q at %d: %v", ws, pos, err)
			}
			if _, err := VerifyCore(s, keys["edge"], keys["core"], vecEdgeID, 0, now); err != ErrInvalid {
				t.Errorf("core: %q at %d: %v", ws, pos, err)
			}
		}
	}
}

func TestDecodeB64Bounds(t *testing.T) {
	for _, c := range []struct {
		s        string
		min, max int
		ok       bool
	}{
		{"AQ", 1, 1, true},
		{"AQ", 2, 2, false},
		{"AQ", 0, 0, false},
		{"AR", 1, 1, false}, // non-zero trailing bits: not the one encoding
		{"AQ==", 1, 3, false},
		{"A Q", 1, 1, false},
		{"\nAQ", 1, 1, false},
		{"", 0, 0, true},
		{"", 1, 1, false},
		{"_-_-", 3, 3, true},
	} {
		b, ok := decodeB64(c.s, c.min, c.max)
		if ok != c.ok || ok && (len(b) < c.min || len(b) > c.max) {
			t.Errorf("%q [%d,%d]: %v %v", c.s, c.min, c.max, b, ok)
		}
	}
}

// TestPassWhitespaceRefused: CR or LF anywhere in a valid pass is refused
// (the independent cases' base pass, as the tester found it accepted).
func TestPassWhitespaceRefused(t *testing.T) {
	c, keys := loadIndep(t)
	seen := false
	for _, v := range c.Passes {
		if v.Name != "base" {
			continue
		}
		seen = true
		now := time.UnixMilli(v.Now)
		if _, err := VerifyPass(v.Pass, keys[v.Key], v.EdgeID, Service(v.Service), v.Rev, now); err != nil {
			t.Fatalf("base pass refused: %v", err)
		}
		for _, ws := range []string{"\n", "\r", "\r\n"} {
			for _, pos := range []int{0, 10, len(v.Pass)} {
				s := v.Pass[:pos] + ws + v.Pass[pos:]
				if _, err := VerifyPass(s, keys[v.Key], v.EdgeID, Service(v.Service), v.Rev, now); err != ErrInvalid {
					t.Errorf("pass with %q at %d: %v", ws, pos, err)
				}
			}
		}
	}
	if !seen {
		t.Fatal("no base pass in the independent cases")
	}
}
