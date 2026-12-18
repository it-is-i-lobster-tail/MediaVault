package render

import (
	"strings"
	"testing"
)

// R3: an Ingress without trusted proxies fails the render, saying why,
// unless server.allowUntrustedProxy accepts it; with a trusted proxy the
// server gets it as MEDIAVAULT_TRUSTED_PROXIES.
func TestP6IngressNeedsTrustedProxies(t *testing.T) {
	tb := newToolbox(t)
	ing := []string{"json:ingress.enabled=true", "ingress.host=m.example.com"}
	r := x5Run(t, tb, "cm", append(ing, "json:server.trustedProxies=[]")...)
	if r.err == "" || !strings.Contains(r.err, "server.trustedProxies: required when ingress.enabled is true") ||
		!strings.Contains(r.err, "per-IP rate limits") || !strings.Contains(r.err, "server.allowUntrustedProxy") {
		t.Fatalf("an Ingress without trusted proxies: %q", r.err)
	}
	if r := x5Run(t, tb, "cm", append(ing, "json:server.allowUntrustedProxy=true")...); r.err != "" || len(r.all("Ingress")) != 1 {
		t.Fatalf("allowUntrustedProxy: %q", r.err)
	}
	if r := x5Run(t, tb, "cm", "json:server.allowUntrustedProxy=\"yes\""); r.err == "" {
		t.Error("a non-boolean allowUntrustedProxy rendered")
	}
	r = x5Run(t, tb, "cm", append(ing, `json:server.trustedProxies=["10.244.0.0/16"]`)...)
	if r.err != "" || !strings.Contains(r.text, "MEDIAVAULT_TRUSTED_PROXIES") || !strings.Contains(r.text, "10.244.0.0/16") {
		t.Fatalf("with a trusted proxy: %q", r.err)
	}
	// Without an Ingress nothing is required.
	if r := x5Run(t, tb, "cm"); r.err != "" {
		t.Fatalf("no Ingress: %q", r.err)
	}
}
