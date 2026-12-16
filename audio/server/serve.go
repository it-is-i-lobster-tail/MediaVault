package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func mark(c Config, name string, on bool) {
	p := filepath.Join(c.ScratchDir, name)
	if !on {
		_ = os.Remove(p)
		return
	}
	f, e := os.CreateTemp(c.ScratchDir, ".probe-")
	if e != nil {
		return
	}
	n := f.Name()
	defer os.Remove(n)
	if f.Close() == nil {
		_ = os.Rename(n, p)
	}
}
func bundle(c Config) (*transport.ServerBundle, error) {
	return transport.LoadServerBundle(c.TLSDir, c.ServerName)
}

// apply installs a validated bundle's client trust and issuing material.
func apply(a *App, b *transport.ServerBundle) {
	a.SetClientTrust(b.Trust)
	a.Enroll.SetBundle(b)
	a.SetCertificateExpiry(b.NotAfter)
	a.SetCertificates(b.Certificates())
	for _, w := range b.Warnings {
		slog.Warn("tls_trust_migration", "detail", w)
	}
	if b.Issuer != nil {
		slog.Info("issuing_intermediate_loaded", "not_after", b.Issuer.NotAfter().Unix())
	} else {
		slog.Info("issuing_intermediate_absent")
	}
}

// expiring returns a GetConfigForClient that serves the current
// configuration until the server credential expires.
func expiring(current *atomic.Pointer[transport.ServerBundle], pick func(*transport.ServerBundle) *tls.Config) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(*tls.ClientHelloInfo) (*tls.Config, error) {
		v := current.Load()
		if !time.Now().Before(v.NotAfter) {
			return nil, errors.New("server credential expired")
		}
		return pick(v), nil
	}
}

// ServeOptions adds to what Serve runs.
type ServeOptions struct {
	// Ready, when set, is called with the opened App before its listeners
	// start, so a combined server can mount the App's handlers on its own
	// listener. The App is closed when Serve returns.
	Ready func(*App)
}

// Serve runs the audio API until ctx ends or the database is fenced:
// the certificate listeners (main, admin and enrollment), catalog and
// podcast imports, backups and the probe markers in the scratch
// directory.
func Serve(ctx context.Context, c Config, opts ServeOptions) error {
	mark(c, "liveness", false)
	mark(c, "readiness", false)
	if e := transport.SelfTest(); e != nil {
		return fmt.Errorf("in-memory TLS self-test failed: %w", e)
	}
	b, e := bundle(c)
	if e != nil {
		slog.Error("tls_bundle_invalid", "reason", e.Error())
		return errors.New("mounted TLS bundle failed validation")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var a *App
	for {
		a, e = Open(c)
		if !errors.Is(e, pgstore.ErrInUse) || !c.Storage.Standby {
			break
		}
		mark(c, "liveness", true)
		select {
		case <-ctx.Done():
			mark(c, "liveness", false)
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	if e != nil {
		return e
	}
	defer a.Close()
	if c.Storage.Standby {
		// The mounted leaf, trust roots or enrollment CA may have
		// changed during an arbitrarily long period on standby.
		b, e = bundle(c)
		if e != nil {
			return errors.New("mounted TLS bundle failed validation at promotion")
		}
	}
	apply(a, b)
	a.DiscoverBackups()
	if opts.Ready != nil {
		opts.Ready(a)
	}
	raw, e := net.Listen("tcp", c.Listen)
	if e != nil {
		return e
	}
	defer raw.Close()
	var current atomic.Pointer[transport.ServerBundle]
	current.Store(b)
	tag := b.Tag
	// Independent accept budgets keep listener traffic out of the operator
	// connection allowance. Both sockets use the same rotating mTLS profile.
	newAPI := func(l net.Listener, name string, handler http.Handler) (*http.Server, *limitListener) {
		g := &limitListener{Listener: l, conns: map[*tracked]bool{}, refused: &a.Metrics.ConnRefusals, maxConns: c.MaxConnections, maxStarts: c.MaxNewConnectionsPerSecond}
		base := b.Main.Clone()
		base.GetConfigForClient = expiring(&current, func(v *transport.ServerBundle) *tls.Config { return v.Main })
		s := &http.Server{Handler: handler, TLSConfig: base, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
			ErrorLog:    log.New(handshakeCounter{&a.Metrics.HandshakeRefusals, name}, "", 0),
			BaseContext: func(net.Listener) context.Context { return context.Background() },
		}
		return s, g
	}
	srv, gate := newAPI(raw, "main", a.Handler())
	var adminSrv *http.Server
	var adminGate *limitListener
	if c.AdminListen != "" {
		ar, err := net.Listen("tcp", string(c.AdminListen))
		if err != nil {
			// Never fall back to public operator access.
			return err
		}
		defer ar.Close()
		adminSrv, adminGate = newAPI(ar, "admin", a.AdminHandler())
	}
	done := make(chan error, 3)
	// The enrollment listener is unauthenticated attack surface: one route,
	// tight limits and timeouts, the same strict TLS profile without client
	// certificates.
	var enrollSrv *http.Server
	var enrollGate *limitListener
	if c.Enrollment != nil {
		er, e := net.Listen("tcp", c.Enrollment.Listen)
		if e != nil {
			return e
		}
		enrollGate = &limitListener{Listener: er, conns: map[*tracked]bool{}, refused: &a.Metrics.ConnRefusals, maxConns: core.EnrollMaxConns, maxStarts: core.EnrollMaxNewConnsPerSecond,
			sourceConns: core.EnrollPerSourceConns, sourceStarts: core.EnrollPerSourceNewPerSec, maxSources: core.EnrollMaxSources}
		ebase := b.Enroll.Clone()
		ebase.GetConfigForClient = expiring(&current, func(v *transport.ServerBundle) *tls.Config { return v.Enroll })
		enrollSrv = &http.Server{Handler: a.Enroll.RedeemHandler(), TLSConfig: ebase, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 4 << 10, DisableGeneralOptionsHandler: true,
			ErrorLog:    log.New(handshakeCounter{&a.Metrics.HandshakeRefusals, "enrollment"}, "", 0),
			BaseContext: func(net.Listener) context.Context { return context.Background() },
		}
		enrollSrv.SetKeepAlivesEnabled(false)
		go func() {
			done <- enrollSrv.Serve(tls.NewListener(transport.LingerListener(enrollGate), ebase))
		}()
		slog.Info("enrollment_listener_started", "listen", c.Enrollment.Listen, "issuer", b.Issuer != nil)
	}
	closeConnections := func() {
		gate.closeActive()
		if adminGate != nil {
			adminGate.closeActive()
		}
		if enrollGate != nil {
			enrollGate.closeActive()
		}
	}
	var jobs sync.WaitGroup
	run := func(f func()) { jobs.Go(f) }
	run(func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			mark(c, "liveness", true)
			probeCtx, cancel := context.WithTimeout(ctx, time.Second)
			mark(c, "readiness", a.Healthy(probeCtx))
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	run(func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		checked := time.Now()
		lastRejection := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				v, e := bundle(c)
				if e != nil {
					// Count and log each distinct rejection once; the previous
					// bundle stays in force.
					if msg := e.Error(); msg != lastRejection {
						lastRejection = msg
						reason := "other"
						var be *transport.BundleError
						if errors.As(e, &be) {
							reason = be.Reason
						}
						a.Metrics.Counter("tls_bundle_reload_rejected").Add(1)
						a.Metrics.Counter("tls_bundle_reload_rejected_" + reason).Add(1)
						slog.Warn("tls_bundle_rejected", "reason", reason, "detail", msg)
					}
				} else {
					lastRejection = ""
				}
				if e == nil && v.Tag != tag {
					prev := current.Load()
					current.Store(v)
					tag = v.Tag
					apply(a, v)
					// Open connections are dropped only when the server
					// credential or client trust changed, not when only the
					// issuing intermediate did.
					if v.CoreTag != prev.CoreTag {
						closeConnections()
						slog.Info("tls_bundle_rotated", "connections_closed", true)
					} else {
						slog.Info("tls_bundle_rotated", "connections_closed", false)
					}
				}
				if time.Since(checked) >= 24*time.Hour {
					checked = time.Now()
					a.Enroll.CheckIssuer()
				}
				if !time.Now().Before(current.Load().NotAfter) {
					closeConnections()
				}
			}
		}
	})
	run(func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			for lib, root := range c.Libraries {
				if root == "" {
					continue
				}
				if ctx.Err() != nil {
					return
				}
				scanCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
				e := a.Import(scanCtx, lib)
				cancel()
				if e != nil && !errors.Is(e, os.ErrNotExist) {
					slog.Warn("catalog_import_failed", "library_id", lib)
				}
			}
			if c.Podcasts != nil {
				pctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
				if e := a.ImportPodcasts(pctx); e != nil {
					slog.Warn("podcast_import_failed")
				}
				cancel()
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	run(func() {
		t := time.NewTicker(time.Duration(c.BackupIntervalSeconds) * time.Second)
		defer t.Stop()
		for {
			bctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			e := a.ScheduledBackup(bctx)
			cancel()
			if e != nil && ctx.Err() == nil {
				slog.Warn("backup_failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	if adminSrv != nil {
		go func() {
			done <- adminSrv.Serve(tls.NewListener(transport.LingerListener(adminGate), adminSrv.TLSConfig))
		}()
		slog.Info("admin_listener_started", "listen", c.AdminListen)
	}
	go func() { done <- srv.Serve(tls.NewListener(transport.LingerListener(gate), srv.TLSConfig)) }()
	slog.Info("serve_started", "listen", c.Listen, "schema", a.Schema())
	var result error
	select {
	case <-ctx.Done():
	case <-a.Fenced():
		result = pgstore.ErrFenced
		closeConnections()
	case result = <-done:
	}
	stop()
	mark(c, "readiness", false)
	drain, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if enrollSrv != nil {
		_ = enrollSrv.Close()
		enrollGate.closeActive()
	}
	if adminSrv != nil {
		if err := adminSrv.Shutdown(drain); err != nil {
			_ = adminSrv.Close()
		}
		adminGate.closeActive()
	}
	if e = srv.Shutdown(drain); e != nil {
		_ = srv.Close()
	}
	gate.closeActive()
	jobs.Wait()
	mark(c, "liveness", false)
	slog.Info("serve_stopped")
	if errors.Is(result, http.ErrServerClosed) {
		return nil
	}
	return result
}

type limitListener struct {
	net.Listener
	mu      sync.Mutex
	conns   map[*tracked]bool
	period  time.Time
	starts  int
	refused *atomic.Uint64
	// maxConns concurrent connections, maxStarts new connections per second.
	maxConns, maxStarts int
	// Per source (enroll.SourceKey: IPv4 address, IPv6 /64), when set:
	// sourceConns concurrent and sourceStarts new connections per second, so
	// one host cannot take every handshake slot. At most maxSources sources
	// are tracked; when the table is full of live entries, new sources share
	// one overflow budget instead of evicting or refusing tracked ones.
	sourceConns, sourceStarts, maxSources int
	sources                               map[string]*sourceState
}

type sourceState struct {
	conns  int
	period time.Time
	starts int
}

const overflowSource = "*"

// source returns the budget for key, or nil when per-source limits are off.
// Called with l.mu held.
func (l *limitListener) source(key string, now time.Time) (string, *sourceState) {
	if l.sourceConns == 0 {
		return "", nil
	}
	if l.sources == nil {
		l.sources = map[string]*sourceState{}
	}
	if s := l.sources[key]; s != nil {
		return key, s
	}
	if len(l.sources) >= l.maxSources {
		for k, v := range l.sources {
			if k != overflowSource && v.conns == 0 && now.Sub(v.period) >= time.Second {
				delete(l.sources, k)
			}
		}
		if len(l.sources) >= l.maxSources {
			key = overflowSource
			if s := l.sources[key]; s != nil {
				return key, s
			}
		}
	}
	s := &sourceState{}
	l.sources[key] = s
	return key, s
}

// handshakeCounter counts the server's "TLS handshake error" log lines and
// logs every other server error line. net/http prefixes some lines with the
// peer address ("http: ... from 1.2.3.4:5678: ..."); that part is dropped.
// Handler panics never reach here: core recovers them.
type handshakeCounter struct {
	n        *atomic.Uint64
	listener string
}

var peerAddr = regexp.MustCompile(`\[[0-9A-Fa-f:.%a-z]+\]:\d+|\b\d{1,3}(\.\d{1,3}){3}:\d+\b`)

func (h handshakeCounter) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("TLS handshake error")) {
		h.n.Add(1)
		return len(b), nil
	}
	msg := strings.TrimSpace(peerAddr.ReplaceAllString(string(b), "<peer>"))
	if len(msg) > 512 {
		msg = msg[:512]
	}
	slog.Warn("http_server_error", "listener", h.listener, "message", msg)
	return len(b), nil
}

type tracked struct {
	net.Conn
	l    *limitListener
	src  string
	once sync.Once
}

func (c *tracked) Close() error {
	c.once.Do(func() {
		c.l.mu.Lock()
		delete(c.l.conns, c)
		if s := c.l.sources[c.src]; c.src != "" && s != nil {
			s.conns--
		}
		c.l.mu.Unlock()
	})
	return c.Conn.Close()
}

// CloseWrite lets transport.LingerListener half-close an accepted
// connection; the slot stays taken until the lingering close ends.
func (c *tracked) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		q, e := l.Listener.Accept()
		if e != nil {
			return nil, e
		}
		l.mu.Lock()
		now := time.Now()
		if now.Sub(l.period) >= time.Second {
			l.period = now
			l.starts = 0
		}
		key, src := l.source(enroll.SourceKey(q.RemoteAddr().String()), now)
		if src != nil && now.Sub(src.period) >= time.Second {
			src.period, src.starts = now, 0
		}
		if len(l.conns) >= l.maxConns || l.starts >= l.maxStarts || src != nil && (src.conns >= l.sourceConns || src.starts >= l.sourceStarts) {
			l.mu.Unlock()
			l.refused.Add(1)
			q.Close()
			continue
		}
		l.starts++
		if src != nil {
			src.conns++
			src.starts++
		}
		t := &tracked{Conn: q, l: l, src: key}
		l.conns[t] = true
		l.mu.Unlock()
		return t, nil
	}
}
func (l *limitListener) closeActive() {
	l.mu.Lock()
	a := make([]*tracked, 0, len(l.conns))
	for c := range l.conns {
		a = append(a, c)
	}
	l.mu.Unlock()
	for _, c := range a {
		_ = c.Close()
	}
}
