package config

import (
	"log/slog"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// SMTP TLS modes (MEDIAVAULT_SMTP_TLS).
const (
	// SMTPStartTLS upgrades a plain connection with STARTTLS before
	// anything else; a relay that does not offer it is refused.
	SMTPStartTLS = "starttls"
	// SMTPImplicitTLS speaks TLS from the first byte (port 465).
	SMTPImplicitTLS = "tls"
)

// MinAuthKey is the shortest accepted auth key, in bytes.
const MinAuthKey = 32

// SMTP configures the relay that carries email sign-in codes. Empty Addr
// disables email sign-in.
type SMTP struct {
	Addr     string // host:port
	From     string // an RFC 5322 address
	Username string
	// Password comes from MEDIAVAULT_SMTP_PASSWORD_FILE.
	Password Secret
	// TLS is SMTPStartTLS (default) or SMTPImplicitTLS; plain text is
	// never offered.
	TLS string
	// CAFile, if set, is a PEM file of CA certificates that verify the
	// relay instead of the system roots (a private relay).
	CAFile string
}

// SignIn configures the sign-in methods besides OIDC.
type SignIn struct {
	// AuthKey keys the HMACs of email codes and pairing codes; it comes
	// from MEDIAVAULT_AUTH_KEY_FILE. Empty means the server generates one in
	// the data directory (auth.key).
	AuthKey Secret
	SMTP    SMTP
	// AppleAppIDs ("TEAMID.bundle.id") may use this server's passkeys,
	// listed at /.well-known/apple-app-site-association.
	AppleAppIDs []string
}

// EmailEnabled reports whether a relay is configured.
func (s SignIn) EmailEnabled() bool { return s.SMTP.Addr != "" }

var appleAppID = regexp.MustCompile(`^[A-Z0-9]{10}\.[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)

func loadSignIn(get, getenv func(string) string, add func(error)) SignIn {
	var s SignIn
	if getenv("MEDIAVAULT_AUTH_KEY") != "" {
		add(errf("MEDIAVAULT_AUTH_KEY", "not supported: put the key in a file and set MEDIAVAULT_AUTH_KEY_FILE"))
	}
	if f := get("MEDIAVAULT_AUTH_KEY_FILE"); f != "" {
		sec, err := readSecret(f)
		switch {
		case err != nil:
			add(errf("MEDIAVAULT_AUTH_KEY_FILE", "%v", err))
		case len(sec) < MinAuthKey:
			add(errf("MEDIAVAULT_AUTH_KEY_FILE", "the key must be at least %d bytes", MinAuthKey))
		default:
			s.AuthKey = NewSecret(sec)
		}
	}

	m := &s.SMTP
	m.Addr = get("MEDIAVAULT_SMTP_ADDR")
	m.From = get("MEDIAVAULT_SMTP_FROM")
	m.Username = get("MEDIAVAULT_SMTP_USERNAME")
	m.TLS = strings.ToLower(get("MEDIAVAULT_SMTP_TLS"))
	m.CAFile = get("MEDIAVAULT_SMTP_CA_FILE")
	if getenv("MEDIAVAULT_SMTP_PASSWORD") != "" {
		add(errf("MEDIAVAULT_SMTP_PASSWORD", "not supported: put the password in a file and set MEDIAVAULT_SMTP_PASSWORD_FILE"))
	}
	if f := get("MEDIAVAULT_SMTP_PASSWORD_FILE"); f != "" {
		sec, err := readSecret(f)
		if err != nil {
			add(errf("MEDIAVAULT_SMTP_PASSWORD_FILE", "%v", err))
		}
		m.Password = NewSecret(sec)
	}
	switch m.TLS {
	case "":
		m.TLS = SMTPStartTLS
	case SMTPStartTLS, SMTPImplicitTLS:
	default:
		add(errf("MEDIAVAULT_SMTP_TLS", "want %s or %s, got %q (plain text is not offered)", SMTPStartTLS, SMTPImplicitTLS, m.TLS))
	}
	if m.Addr == "" {
		for _, v := range []string{"MEDIAVAULT_SMTP_FROM", "MEDIAVAULT_SMTP_USERNAME", "MEDIAVAULT_SMTP_PASSWORD_FILE", "MEDIAVAULT_SMTP_CA_FILE"} {
			if get(v) != "" {
				add(errf(v, "set without MEDIAVAULT_SMTP_ADDR"))
			}
		}
	} else {
		if host, port, err := net.SplitHostPort(m.Addr); err != nil || host == "" || port == "" {
			add(errf("MEDIAVAULT_SMTP_ADDR", "%q: want host:port", m.Addr))
		}
		if err := checkFrom(m.From); err != nil {
			add(err)
		}
		if (m.Username == "") != !m.Password.IsSet() {
			add(errf("MEDIAVAULT_SMTP_USERNAME", "MEDIAVAULT_SMTP_USERNAME and MEDIAVAULT_SMTP_PASSWORD_FILE go together"))
		}
		if m.CAFile != "" && !filepath.IsAbs(m.CAFile) {
			add(errf("MEDIAVAULT_SMTP_CA_FILE", "%q is not an absolute path", m.CAFile))
		}
	}

	if v := get("MEDIAVAULT_APPLE_APP_IDS"); v != "" {
		for _, id := range splitList(v, ",") {
			if !appleAppID.MatchString(id) {
				add(errf("MEDIAVAULT_APPLE_APP_IDS", "%q: want TEAMID.bundle.id (a 10-character team id)", id))
				continue
			}
			s.AppleAppIDs = append(s.AppleAppIDs, id)
		}
	}
	return s
}

func checkFrom(v string) error {
	if v == "" {
		return errf("MEDIAVAULT_SMTP_FROM", "required when MEDIAVAULT_SMTP_ADDR is set")
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return errf("MEDIAVAULT_SMTP_FROM", "contains a control character")
		}
	}
	if _, err := mail.ParseAddress(v); err != nil {
		return errf("MEDIAVAULT_SMTP_FROM", "%q is not an email address", v)
	}
	return nil
}

// PasskeyRP returns the WebAuthn relying party for the public URL: its
// host as the RP id and its origin. Passkeys need a public https URL whose
// host is a name (WebAuthn forbids IP addresses as RP ids); plain
// http://localhost is accepted for development and tests. ok false comes
// with the reason, for the start-up log.
func (c Server) PasskeyRP() (rpID, origin string, ok bool, reason string) {
	if c.PublicURL == "" {
		return "", "", false, "MEDIAVAULT_PUBLIC_URL is not set"
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil {
		return "", "", false, "MEDIAVAULT_PUBLIC_URL does not parse"
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return "", "", false, "MEDIAVAULT_PUBLIC_URL's host is an IP address; passkeys need a host name"
	}
	if u.Scheme != "https" && host != "localhost" {
		return "", "", false, "MEDIAVAULT_PUBLIC_URL is not https"
	}
	return strings.ToLower(host), u.Scheme + "://" + strings.ToLower(u.Host), true, ""
}

// LogValue prints the sign-in settings; secrets only as set/unset.
func (s SignIn) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("auth_key_set", s.AuthKey.IsSet()),
		slog.String("smtp_addr", s.SMTP.Addr),
		slog.String("smtp_from", s.SMTP.From),
		slog.String("smtp_username", s.SMTP.Username),
		slog.Bool("smtp_password_set", s.SMTP.Password.IsSet()),
		slog.String("smtp_tls", s.SMTP.TLS),
		slog.String("smtp_ca_file", s.SMTP.CAFile),
		slog.Any("apple_app_ids", s.AppleAppIDs),
	)
}
