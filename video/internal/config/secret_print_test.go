package config

import (
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// TestSecretNeverPrintedAnyShape: a Secret prints none of its value in any shape
// or verb, alone or inside the configuration.
func TestSecretNeverPrintedAnyShape(t *testing.T) {
	// No English: four letters of a word would match type names.
	const value = "q7\xf1\xf2\xf3Zx\xe4\xe5W9k\xd1\xd2vJ"
	s := NewSecret(value)
	var zero Secret
	needles := []byte(value)
	secrettest.NeverPrinted(t, "Secret", s, needles)
	secrettest.NeverPrinted(t, "*Secret", &s, needles)
	c := Server{URLSigningKey: s, OIDC: OIDC{ClientSecret: s}, SignIn: SignIn{AuthKey: s, SMTP: SMTP{Password: s}}, Database: Database{PostgresURL: s}}
	secrettest.NeverPrinted(t, "Server", c, needles)
	secrettest.NeverPrinted(t, "Server.Redacted", c.Redacted(), needles)
	secrettest.NeverPrinted(t, "OIDC", c.OIDC, needles)
	secrettest.NeverPrinted(t, "SignIn", c.SignIn, needles)
	secrettest.NeverPrinted(t, "Database", c.Database, needles)
	if s.Reveal() != value || !s.IsSet() || zero.IsSet() || zero.Reveal() != "" || NewSecret("").IsSet() {
		t.Fatal("Reveal or IsSet changed meaning")
	}
	if !s.Equal(NewSecret(value)) || s.Equal(NewSecret(value+"x")) || !zero.Equal(NewSecret("")) {
		t.Fatal("Equal compares the wrong thing")
	}
}
