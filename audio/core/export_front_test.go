package core

import "net/http/httptest"

// FrontClientAddr exposes the front listener's client address rule to tests.
func FrontClientAddr(a *App, peer, xff string) string {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = peer
	r.Header.Set("X-Forwarded-For", xff)
	return a.front.clientAddr(r)
}
