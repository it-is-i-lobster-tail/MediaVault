package main

import (
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/introspect"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// The configuration refuses what the token check would refuse at start,
// so a short secret is reported with the other configuration problems.
func TestInternalSecretFloorMatchesIntrospect(t *testing.T) {
	if config.MinInternalSecret != introspect.MinSecret {
		t.Fatalf("config.MinInternalSecret %d, introspect.MinSecret %d", config.MinInternalSecret, introspect.MinSecret)
	}
}
