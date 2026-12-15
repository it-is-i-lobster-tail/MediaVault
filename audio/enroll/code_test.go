package enroll

import (
	"strings"
	"testing"
	"time"
)

func TestCodes(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		c, e := NewCode()
		if e != nil {
			t.Fatal(e)
		}
		if len(c) != CodeLen || !codePattern.MatchString(c) || seen[c] || seen[Selector(c)] {
			t.Fatalf("code %q", c)
		}
		seen[c], seen[Selector(c)] = true, true
		if n, ok := NormalizeCode(" " + strings.ToUpper(c) + "\n"); !ok || n != c {
			t.Fatal("normalize")
		}
		if !codeMatches(c, HashCode(c)) || codeMatches(c, HashCode(c[:CodeLen-1]+"a")) && c[CodeLen-1] != 'a' {
			t.Fatal("hash comparison")
		}
	}
	for _, bad := range []string{"", "abc", strings.Repeat("a", 33), strings.Repeat("a", 35), strings.Repeat("1", 34), strings.Repeat("a", 33) + "!", strings.Repeat("a", 33) + "8"} {
		if _, ok := NormalizeCode(bad); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
	if HashCode("a") == HashCode("b") || len(HashCode("a")) != 64 {
		t.Fatal("hash")
	}
}

func TestQRRoundTripAndSize(t *testing.T) {
	code, _ := NewCode()
	q := QR{ServerName: "neptone.example.net", EnrollAddress: "neptone.example.net:8444", APIAddress: "neptone.example.net:8443", Code: code, ExpiresAt: time.Now().Add(10 * time.Minute).Unix()}
	for i := range q.ServerCASHA256 {
		q.ServerCASHA256[i] = byte(i * 7)
	}
	s := q.String()
	if !strings.HasPrefix(s, "neptone://enroll?v=1&n=neptone.example.net&e=neptone.example.net:8444&a=neptone.example.net:8443&ca=") || len(s) > 220 {
		t.Fatalf("payload %d %q", len(s), s)
	}
	got, e := ParseQR(s)
	if e != nil || got != q {
		t.Fatalf("round trip %v %+v", e, got)
	}
	v6 := q
	v6.EnrollAddress, v6.APIAddress = "[2001:db8::1]:8444", "[2001:db8::1]:8443"
	if got, e = ParseQR(v6.String()); e != nil || got != v6 || strings.Contains(v6.String(), "[") {
		t.Fatalf("IPv6 %v %q", e, v6.String())
	}
	f := q.Fields()
	if f.ServerCASHA256 == "" || len(f.ServerCASHA256) != 43 || f.Code != code || f.ExpiresAt != q.ExpiresAt {
		t.Fatalf("fields %+v", f)
	}
	ca := s[strings.Index(s, "&ca=")+4 : strings.Index(s, "&c=")]
	for name, bad := range map[string]string{
		"scheme":         strings.Replace(s, "neptone://", "https://", 1),
		"host":           strings.Replace(s, "//enroll", "//other", 1),
		"version 2":      strings.Replace(s, "v=1", "v=2", 1),
		"missing code":   strings.Replace(s, "&c="+code, "", 1),
		"duplicate code": s + "&c=" + code,
		"extra field":    s + "&z=1",
		"short ca":       strings.Replace(s, ca, ca[:40], 1),
		"bad code":       strings.Replace(s, "&c="+code, "&c="+strings.ToUpper(code), 1),
		"bad expiry":     strings.Replace(s, "&x=", "&x=-", 1),
		"bad address":    strings.Replace(s, "e=neptone.example.net:8444", "e=neptone.example.net", 1),
		"bad name":       strings.Replace(s, "n=neptone.example.net", "n=bad_name", 1),
		"fragment":       s + "#x",
		"semicolon":      strings.Replace(s, "&x=", ";x=", 1),
		"huge":           s + strings.Repeat("a", 1024),
		"keys reordered": strings.Replace(strings.Replace(s, "&e=neptone.example.net:8444&a=neptone.example.net:8443", "&a=neptone.example.net:8443&e=neptone.example.net:8444", 1), "", "", 1),
		"code first":     "neptone://enroll?c=" + code + "&" + strings.Replace(strings.TrimPrefix(s, "neptone://enroll?"), "&c="+code, "", 1),
		"encoded letter": strings.Replace(s, "n=neptone", "n=%6Eeptone", 1),
		"encoded colon":  strings.Replace(s, "e=neptone.example.net:8444", "e=neptone.example.net%3A8444", 1),
		"encoded digit":  strings.Replace(s, "&x=", "&x=%31", 1),
		"lower hex":      strings.Replace(s, "v=1", "v=%31", 1),
		"path slash":     strings.Replace(s, "enroll?", "enroll/?", 1),
		"empty pair":     strings.Replace(s, "&c=", "&&c=", 1),
		"plus":           strings.Replace(s, "n=neptone", "n=neptone+", 1),
		"padded ca":      strings.Replace(s, ca, ca+"=", 1),
	} {
		if _, e := ParseQR(bad); e == nil {
			t.Fatalf("%s accepted: %s", name, bad)
		}
	}
}

func FuzzParseQR(f *testing.F) {
	code, _ := NewCode()
	q := QR{ServerName: "localhost", EnrollAddress: "127.0.0.1:8444", APIAddress: "127.0.0.1:8443", Code: code, ExpiresAt: 1}
	f.Add(q.String())
	f.Fuzz(func(t *testing.T, s string) {
		q, e := ParseQR(s)
		if e != nil {
			return
		}
		again, e := ParseQR(q.String())
		if e != nil || again != q || q.String() != s {
			t.Fatalf("accepted payload is not canonical: %q", s)
		}
	})
}

func TestIPLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := newIPLimiter(3, 2)
	for i := 0; i < 3; i++ {
		if !l.allow("a", now) {
			t.Fatal("under limit refused")
		}
	}
	if l.allow("a", now) || !l.allow("b", now) {
		t.Fatal("per-IP limit")
	}
	if !l.allow("a", now.Add(time.Minute)) {
		t.Fatal("window did not reset")
	}
	l.fail("c", now)
	if !l.allow("c", now) {
		t.Fatal("blocked after one failure")
	}
	l.fail("c", now)
	if l.allow("c", now.Add(time.Minute)) || l.allow("c", now.Add(14*time.Minute)) {
		t.Fatal("not blocked after failure limit")
	}
	if !l.allow("c", now.Add(16*time.Minute)) {
		t.Fatal("block did not expire")
	}
	// A full table sends new sources to one shared overflow budget, which
	// failures never block; tracked sources keep their own budgets.
	l = newIPLimiter(2, 1)
	l.maxTracked = 2
	l.allow("192.0.2.1", now)
	l.allow("192.0.2.2", now)
	if !l.allow("192.0.2.3", now) || !l.allow("192.0.2.4", now) || l.allow("192.0.2.5", now) {
		t.Fatal("overflow budget")
	}
	l.fail("192.0.2.3", now)
	if !l.allow("192.0.2.2", now) || len(l.m) != 2 {
		t.Fatal("overflow touched tracked sources")
	}
	if !l.allow("192.0.2.5", now.Add(time.Minute)) {
		t.Fatal("overflow blocked by a failure")
	}
	if !l.allow("192.0.2.9", now.Add(16*time.Minute)) || l.m["192.0.2.9"] == nil {
		t.Fatal("expired entries not evicted")
	}
	// An IPv6 /64 is one source.
	l = newIPLimiter(1, 10)
	if !l.allow("[2001:db8:1:2::1]:443", now) || l.allow("[2001:db8:1:2:ffff::9]:1", now) || !l.allow("[2001:db8:1:3::1]:1", now) {
		t.Fatal("IPv6 /64 keying")
	}
}

func TestSourceKey(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7:443":            "192.0.2.7",
		"[::ffff:192.0.2.7]:1":     "192.0.2.7",
		"[2001:db8:a:b:c:d:e:f]:9": "2001:db8:a:b::/64",
		"2001:db8:a:b::1":          "2001:db8:a:b::/64",
		"[fe80::1%eth0]:1":         "fe80::/64",
		"not-an-address":           "not-an-address",
	} {
		if got := SourceKey(in); got != want {
			t.Errorf("SourceKey(%q) = %q, want %q", in, got, want)
		}
	}
}
