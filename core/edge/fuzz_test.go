package edge

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The fuzz targets are seeded with every vector, the independent cases
// and the malformed texts the tests name, so `go test` alone runs them
// over all of those; `go test -fuzz` explores from there.

// fuzzNow keeps a fuzzed clock in a range real clocks have (the
// verifiers' arithmetic is in unix milliseconds and needs no years past
// 30000).
func fuzzNow(ms int64) time.Time {
	if ms < 0 {
		ms = -(ms + 1)
	}
	return time.UnixMilli(ms % (1 << 50))
}

type fuzzSeeds struct {
	tickets, passes []string
	nows            []int64
}

func loadFuzzSeeds(f *testing.F) fuzzSeeds {
	f.Helper()
	var s fuzzSeeds
	var tv TicketVectors
	readVectorFileF(f, "tickets.json", &tv)
	for _, v := range tv.Vectors {
		s.tickets = append(s.tickets, v.Ticket)
		s.nows = append(s.nows, v.Check.NowMS)
	}
	var pv PassVectors
	readVectorFileF(f, "passes.json", &pv)
	for _, v := range pv.Vectors {
		s.passes = append(s.passes, v.Pass)
		s.nows = append(s.nows, v.Check.NowMS)
	}
	var ic indepCases
	readVectorFileF(f, "independent_cases.json", &ic)
	for _, v := range ic.Tickets {
		s.tickets = append(s.tickets, v.Ticket)
	}
	for _, v := range ic.Passes {
		s.passes = append(s.passes, v.Pass)
	}
	for _, bad := range []string{
		strings.Repeat("\n", TicketTextLen), strings.Repeat("\n", TicketTextLen-2) + "AQ", strings.Repeat("\r", TicketTextLen),
		"", "=", "\r\n",
	} {
		s.tickets = append(s.tickets, bad)
		s.passes = append(s.passes, bad)
	}
	s.tickets = append(s.tickets, tv.Vectors[0].Ticket[:TicketTextLen-1]+"\n", "\n"+tv.Vectors[0].Ticket)
	s.passes = append(s.passes, pv.Vectors[0].Pass+"\r\n", "\n"+pv.Vectors[0].Pass)
	slices.Sort(s.nows)
	s.nows = slices.Compact(s.nows)
	return s
}

func readVectorFileF(f *testing.F, name string, v any) {
	f.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		f.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		f.Fatal(err)
	}
}

func FuzzServiceOf(f *testing.F) {
	s := loadFuzzSeeds(f)
	for _, tk := range s.tickets {
		f.Add("GET", "/o/v1/"+tk, "")
	}
	for _, p := range []string{"/", "/admin", "/api/v1/admin/users", "/core/v1/setup/claim", "/edge/v1/policy", "/s/v1/music/search",
		"/v1/search", "/v1/me/bookmarks/x", "/o/v1/", "/o/v1/x/y", "/core/v1/auth/../setup/claim", "/v1//admin/scans"} {
		f.Add("GET", p, "scope=music")
	}
	known := map[Class]bool{ClassAccount: true, ClassAdmin: true, ClassLink: true, ClassAudioShared: true, ClassVideo: true,
		ClassMusic: true, ClassAudiobooks: true, ClassPodcasts: true, ClassWeb: true, ClassNone: true}
	f.Fuzz(func(t *testing.T, method, p, rawQuery string) {
		q, _ := url.ParseQuery(rawQuery)
		c := ServiceOf(method, p, q)
		if !known[c] {
			t.Fatalf("unknown class %q", c)
		}
		if strings.Contains(strings.ToLower(p), "admin") && c != ClassAdmin && c != ClassWeb && c != ClassNone && c != ClassLink {
			// An admin path never reads as a service; the classifier
			// decides admin on the cleaned path, so recheck it the same way.
			if ServiceOf(method, strings.ToLower(p), q) == ClassAdmin {
				t.Fatalf("%q reads as %q but its lower case is admin", p, c)
			}
		}
	})
}

func FuzzVerifyEdge(f *testing.F) {
	s := loadFuzzSeeds(f)
	for i, tk := range s.tickets {
		f.Add(tk, s.nows[i%len(s.nows)], uint64(42))
	}
	keys, _ := vectorKeys()
	f.Fuzz(func(t *testing.T, tk string, nowMS int64, rev uint64) {
		now := fuzzNow(nowMS)
		got, err := VerifyEdge(tk, keys["edge"], vecEdgeID, rev, now)
		if err != nil {
			if err != ErrInvalid || got != (Ticket{}) {
				t.Fatalf("refused with %+v, %v", got, err)
			}
			return
		}
		// The edge cannot check the core MAC, so only the bytes it
		// checks (0-65, the first 88 characters) must re-encode.
		again, err := EncodeTicket(got, keys["edge"], keys["core"], time.UnixMilli(got.Expires-1))
		if err != nil || len(tk) != TicketTextLen || again[:88] != tk[:88] {
			t.Fatalf("accepted %q does not re-encode: %q, %v", tk, again, err)
		}
	})
}

func FuzzVerifyCore(f *testing.F) {
	s := loadFuzzSeeds(f)
	for i, tk := range s.tickets {
		f.Add(tk, s.nows[i%len(s.nows)], uint64(42), i%2 == 0)
	}
	keys, _ := vectorKeys()
	f.Fuzz(func(t *testing.T, tk string, nowMS int64, rev uint64, edgeAudience bool) {
		now := fuzzNow(nowMS)
		edgeID, edgeKey := "", keys["core_second"]
		if edgeAudience {
			edgeID, edgeKey = vecEdgeID, keys["edge"]
		}
		got, err := VerifyCore(tk, edgeKey, keys["core"], edgeID, rev, now)
		if err != nil {
			if err != ErrInvalid || got != (Ticket{}) {
				t.Fatalf("refused with %+v, %v", got, err)
			}
			return
		}
		again, err := EncodeTicket(got, edgeKey, keys["core"], time.UnixMilli(got.Expires-1))
		if err != nil || again != tk {
			t.Fatalf("accepted %q does not re-encode: %q, %v", tk, again, err)
		}
	})
}

func FuzzVerifyPass(f *testing.F) {
	s := loadFuzzSeeds(f)
	for i, p := range s.passes {
		f.Add(p, s.nows[i%len(s.nows)], uint64(42), uint8(i))
	}
	keys, _ := vectorKeys()
	f.Fuzz(func(t *testing.T, p string, nowMS int64, rev uint64, svc uint8) {
		now := fuzzNow(nowMS)
		service := Services[int(svc)%len(Services)]
		got, err := VerifyPass(p, keys["edge"], vecEdgeID, service, rev, now)
		if err != nil {
			if err != ErrInvalid || !reflect.DeepEqual(got, Pass{}) {
				t.Fatalf("refused with %+v, %v", got, err)
			}
			return
		}
		again, err := EncodePass(got, keys["edge"], vecEdgeID, time.UnixMilli(got.Expires-1))
		if err != nil || again != p {
			t.Fatalf("accepted %q does not re-encode: %q, %v", p, again, err)
		}
	})
}

func FuzzDecodePolicy(f *testing.F) {
	f.Add([]byte(minimalPolicy))
	f.Add([]byte(fullPolicy))
	for _, doc := range []string{``, `null`, `[]`, `{}`, `{"revision":1,"revision":2}`, `{"Revision":1}`,
		`{"revision":1,"services":{"video":{"mode":"serve"},"video":{"mode":"off"}},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`,
		`{"revision":9223372036854775808}`, `{"services":{"video":{"Mode":"pass"}}}`, `{"placements":[{"id":1}]}`} {
		f.Add([]byte(doc))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		p, err := DecodePolicy(doc)
		if err != nil {
			if !reflect.DeepEqual(p, Policy{}) {
				t.Fatalf("refused but returned %+v", p)
			}
			return
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		p2, err := DecodePolicy(b)
		if err != nil || !reflect.DeepEqual(p, p2) {
			t.Fatalf("accepted policy does not round-trip: %s: %v", b, err)
		}
	})
}
