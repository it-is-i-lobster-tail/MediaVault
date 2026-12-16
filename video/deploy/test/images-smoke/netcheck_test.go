package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseCheckRejectsIncompleteTargets(t *testing.T) {
	for _, chk := range []string{
		"blocked:tcp:", "blocked:tcp::443", "blocked:tcp:10.0.0.1:", "blocked:tcp:10.0.0.1",
		"blocked:dns:", "blocked:dns: ", "ok:http:", "ok:http://", "ok:http:/path", "ok:http:ftp://h/",
		"maybe:tcp:h:1", "blocked:udp:h:1", "blocked", "blocked:tcp",
	} {
		if _, _, _, err := parseCheck(chk); err == nil {
			t.Errorf("%q accepted", chk)
		}
	}
	for _, chk := range []string{"blocked:tcp:10.0.0.1:443", "ok:dns:kubernetes.default.svc.cluster.local", "ok:http:http://10.0.0.1:8000/", "blocked:tcp:[::1]:80"} {
		if _, _, _, err := parseCheck(chk); err != nil {
			t.Errorf("%q: %v", chk, err)
		}
	}
}

// Only a timeout is "blocked"; a refusal or any other answer is an error,
// whatever the check wanted.
func TestOutcomeOnlyTimeoutIsBlocked(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	if got, d := outcome(reach("tcp", closed, 2*time.Second)); got != "error" {
		t.Errorf("refused connection: %s%s", got, d)
	}
	if got, d := outcome(reach("http", "http://"+closed+"/", 2*time.Second)); got != "error" {
		t.Errorf("refused http: %s%s", got, d)
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	if got, d := outcome(reach("http", slow.URL, 200*time.Millisecond)); got != "blocked" {
		t.Errorf("timed-out http: %s%s", got, d)
	}
	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	if got, _ := outcome(reach("http", notFound.URL, 2*time.Second)); got != "error" {
		t.Errorf("404: %s", got)
	}
	for err, want := range map[error]string{
		nil:                                   "ok",
		context.DeadlineExceeded:              "blocked",
		fmt.Errorf("x: %w", context.Canceled): "error",
		&net.DNSError{Err: "timeout", IsTimeout: true}:       "blocked",
		&net.DNSError{Err: "no such host", IsNotFound: true}: "error",
		errors.New("missing address"):                        "error",
	} {
		if got, _ := outcome(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}
