// Command neptone-console serves the Neptone admin console.
//
//	neptone-console serve            run the HTTPS console (default)
//	neptone-console probe [-upstream] exec health probe: handshake with the
//	                                 local listener and GET /healthz; with
//	                                 -upstream also call the API as the console
//
// Every setting has an environment variable (NEPTONE_CONSOLE_*) so the
// container needs no arguments. Files in the console directory (-dir):
//
//	web-cert.pem, web-key.pem  browser-facing ECDSA P-384 chain and key
//	web-ca.pem                 optional private console CA that must anchor it
//	api-cert.pem, api-key.pem  ML-DSA-65 client chain urn:neptone:console:<label>
//	operator-ca.pem            the operator root (validates the console's chain)
//	server-ca.pem              the API's server root
//
// The bootstrap secret is a separate file (-secret), 32 to 512 bytes, not
// predictable (at least 10 distinct characters, about 128 bits); start fails
// otherwise.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/webApp/server"
)

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

type opts struct {
	dir, listen, name, origin, api, apiName, secret, oidcConfig string
	idle, absolute                                              time.Duration
	trusted                                                     []netip.Prefix
	maxConns                                                    int
}

func parse(args []string) (*opts, *flag.FlagSet, error) {
	f := flag.NewFlagSet("neptone-console", flag.ContinueOnError)
	o := &opts{}
	f.StringVar(&o.dir, "dir", env("NEPTONE_CONSOLE_DIR", "/etc/neptone-console"), "console TLS directory")
	f.StringVar(&o.listen, "listen", env("NEPTONE_CONSOLE_LISTEN", ":8445"), "HTTPS listen address")
	f.StringVar(&o.name, "name", env("NEPTONE_CONSOLE_NAME", "localhost"), "DNS name in the browser-facing certificate")
	f.StringVar(&o.origin, "origin", env("NEPTONE_CONSOLE_ORIGIN", ""), "comma-separated public origins, e.g. https://localhost:18445")
	f.StringVar(&o.api, "api", env("NEPTONE_CONSOLE_API", "api:8443"), "API host:port")
	f.StringVar(&o.apiName, "api-name", env("NEPTONE_CONSOLE_API_NAME", "localhost"), "API TLS server name")
	f.StringVar(&o.oidcConfig, "oidc-config", env("NEPTONE_CONSOLE_OIDC_CONFIG", ""), "named operator OIDC configuration file (disables bootstrap access)")
	f.StringVar(&o.secret, "secret", env("NEPTONE_CONSOLE_SECRET", ""), "bootstrap secret file (default <dir>/bootstrap-secret)")
	idle, e := time.ParseDuration(env("NEPTONE_CONSOLE_IDLE_TIMEOUT", "15m"))
	if e != nil {
		return nil, nil, fmt.Errorf("NEPTONE_CONSOLE_IDLE_TIMEOUT: %w", e)
	}
	abs, e := time.ParseDuration(env("NEPTONE_CONSOLE_ABSOLUTE_TIMEOUT", "8h"))
	if e != nil {
		return nil, nil, fmt.Errorf("NEPTONE_CONSOLE_ABSOLUTE_TIMEOUT: %w", e)
	}
	trusted := f.String("trusted-proxies", env("NEPTONE_CONSOLE_TRUSTED_PROXIES", ""), "comma-separated CIDRs of reverse proxies whose X-Forwarded-For is believed (default: none, the header is ignored)")
	maxConns, e := strconv.Atoi(env("NEPTONE_CONSOLE_MAX_CONNS", "256"))
	if e != nil {
		return nil, nil, fmt.Errorf("NEPTONE_CONSOLE_MAX_CONNS: %w", e)
	}
	f.IntVar(&o.maxConns, "max-conns", maxConns, "concurrent browser connections")
	f.DurationVar(&o.idle, "idle-timeout", idle, "session idle timeout")
	f.DurationVar(&o.absolute, "absolute-timeout", abs, "session absolute lifetime")
	if e := f.Parse(args); e != nil {
		return nil, nil, e
	}
	if o.oidcConfig != "" && o.secret != "" {
		return nil, nil, errors.New("oidc-config and secret are mutually exclusive")
	}
	if o.secret == "" && o.oidcConfig == "" {
		o.secret = filepath.Join(o.dir, "bootstrap-secret")
	}
	if o.trusted, e = console.ParseTrustedProxies(*trusted); e != nil {
		return nil, nil, e
	}
	if o.maxConns < 1 || o.maxConns > 65536 {
		return nil, nil, errors.New("max-conns must be 1-65536")
	}
	if o.origin == "" {
		_, port, _ := net.SplitHostPort(o.listen)
		o.origin = "https://" + o.name
		if port != "" && port != "443" {
			o.origin += ":" + port
		}
	}
	if o.idle < 10*time.Second || o.idle > 24*time.Hour || o.absolute < o.idle || o.absolute > 24*time.Hour {
		return nil, nil, errors.New("timeouts: idle must be 10s–24h and absolute between idle and 24h")
	}
	return o, f, nil
}

func (o *opts) path(name string) string { return filepath.Join(o.dir, name) }

func (o *opts) upstream() (*console.Upstream, error) {
	return console.NewUpstream(console.UpstreamConfig{
		Address: o.api, ServerName: o.apiName,
		CertFile: o.path("api-cert.pem"), KeyFile: o.path("api-key.pem"),
		OperatorCA: o.path("operator-ca.pem"), ServerCA: o.path("server-ca.pem"),
	})
}

func serve(o *opts) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	var secret console.Secret
	if o.oidcConfig == "" {
		var e error
		secret, e = console.LoadSecret(o.secret)
		if e != nil {
			return e // fails start: missing, shorter than 32, longer than 512 bytes or predictable
		}
		if fi, e := os.Stat(o.secret); e == nil && fi.Mode().Perm()&0o004 != 0 {
			log.Warn("bootstrap_secret_world_readable", "hint", "mount it with mode 0400")
		}
	}
	origins, ok := console.ParseOrigins(o.origin)
	if !ok {
		return errors.New("origin must be a comma-separated list of https://host[:port]")
	}
	up, e := o.upstream()
	if e != nil {
		return e
	}
	webCA := o.path("web-ca.pem")
	if _, e := os.Stat(webCA); e != nil {
		webCA = ""
	}
	s, e := console.New(console.Config{
		Listen: o.listen, Name: o.name, Origins: origins,
		WebCert: o.path("web-cert.pem"), WebKey: o.path("web-key.pem"), WebCA: webCA,
		Secret: secret, OIDCConfig: o.oidcConfig, Sessions: console.SessionConfig{Idle: o.idle, Absolute: o.absolute},
		TrustedProxies: o.trusted, MaxConns: o.maxConns,
		Upstream: up, Log: log,
	})
	if e != nil {
		return e
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if e := up.Check(ctx); e != nil {
			log.Warn("upstream_check_failed", "error", e.Error(), "hint", "bind the console certificate with POST /v1/admin/devices (role operator)")
		} else {
			log.Info("upstream_check_ok", "api", o.api)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return s.Run(ctx)
}

// probe handshakes with the local listener like a browser would (TLS 1.3,
// X25519MLKEM768, the console's own chain as trust) and expects 204 from
// /healthz.
func probe(o *opts, upstream bool) error {
	pool := x509.NewCertPool()
	for _, p := range []string{o.path("web-cert.pem"), o.path("web-ca.pem")} {
		b, e := os.ReadFile(p)
		if e != nil {
			continue
		}
		for len(b) > 0 {
			var blk *pem.Block
			blk, b = pem.Decode(b)
			if blk == nil {
				break
			}
			if c, e := x509.ParseCertificate(blk.Bytes); e == nil {
				pool.AddCert(c)
			}
		}
	}
	_, port, e := net.SplitHostPort(o.listen)
	if e != nil {
		return e
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, RootCAs: pool, ServerName: o.name},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
		},
		Proxy: nil,
	}
	c := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "https://"+net.JoinHostPort(o.name, port)+"/healthz", nil)
	req.Host = hostOf(o.origin)
	resp, e := c.Do(req)
	if e != nil {
		return e
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("healthz answered %d", resp.StatusCode)
	}
	if upstream {
		up, e := o.upstream()
		if e != nil {
			return e
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return up.Check(ctx)
	}
	return nil
}

// hostOf returns the host[:port] of the first origin.
func hostOf(origins string) string {
	for i := 0; i < len(origins); i++ {
		if origins[i] == ',' {
			origins = origins[:i]
			break
		}
	}
	return origins[len("https://"):]
}

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && (args[0] == "serve" || args[0] == "probe") {
		cmd, args = args[0], args[1:]
	}
	up := false
	if cmd == "probe" && len(args) > 0 && args[0] == "-upstream" {
		up, args = true, args[1:]
	}
	o, _, e := parse(args)
	if e == nil {
		if cmd == "probe" {
			e = probe(o, up)
		} else {
			e = serve(o)
		}
	}
	if e != nil {
		if !errors.Is(e, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "neptone-console:", e)
		}
		os.Exit(1)
	}
}
