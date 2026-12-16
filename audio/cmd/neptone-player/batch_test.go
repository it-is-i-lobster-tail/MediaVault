package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBatchReusesOneConnection(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("ETag", `"`+r.Method+`"`)
		if r.Header.Get("Idempotency-Key") != "" {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		if r.URL.Path == "/v1/plain" {
			w.Write([]byte("not json"))
			return
		}
		w.Write([]byte(`{"path":"` + r.URL.Path + `","body":` + string(append([]byte("0"), b...)[min(1, len(b)):]) + `}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	in := strings.Join([]string{
		`{"method":"get","path":"/v1/a"}`,
		``,
		`{"method":"POST","path":"/v1/b","body":{"x":1},"headers":{"Idempotency-Key":"k"}}`,
		`{"method":"GET","path":"/v1/plain"}`,
	}, "\n")
	var out bytes.Buffer
	if e := batch(t.Context(), srv.Client(), srv.URL, strings.NewReader(in), &out); e != nil {
		t.Fatal(e)
	}
	want := `{"body":{"path":"/v1/a","body":0},"etag":"\"GET\"","replayed":false,"status":200}
{"body":{"path":"/v1/b","body":{"x":1}},"etag":"\"POST\"","replayed":true,"status":200}
{"body_bytes":8,"etag":"\"GET\"","replayed":false,"status":200}
`
	if out.String() != want {
		t.Fatalf("got\n%s", out.String())
	}
	if conns.Load() != 1 {
		t.Fatalf("%d connections", conns.Load())
	}
	for _, bad := range []string{`{"method":"GET","path":"https://x/v1/a"}`, `{"method":"TRACE","path":"/v1/a"}`, `{"method":"GET","path":"/v1/a","headers":{"Host":"x"}}`, `nope`} {
		if e := batch(t.Context(), srv.Client(), srv.URL, strings.NewReader(bad), io.Discard); e == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
