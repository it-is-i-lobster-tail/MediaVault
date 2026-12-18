package db

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgconn"
)

// Post-quantum TLS to Postgres. The connection's TLS (whatever sslmode
// the connection string asks for) always offers the hybrid ML-KEM key
// exchanges first, the classical groups after them, so a server that
// lists a hybrid group in its ssl_groups (Postgres 18 built with OpenSSL
// 3.5 or later) agrees one, and an older server still connects. The list
// is set here rather than left to Go's default so that it holds whatever
// GODEBUG says. RequirePQC refuses any connection that did not agree a
// hybrid group, plain-text ones included. TLS 1.3 signs the handshake, so
// a man in the middle cannot talk a server down to a classical group
// unnoticed.

// pqcGroups are the hybrid post-quantum key exchanges, in Go's order.
var pqcGroups = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

// tlsGroups is what every Postgres TLS handshake offers.
var tlsGroups = append(slices.Clone(pqcGroups), tls.X25519, tls.CurveP256, tls.CurveP384)

// PostgresOption changes how OpenPostgres and its variants connect.
type PostgresOption func(*pgOptions)

type pgOptions struct {
	requirePQC bool
}

// RequirePQC makes every connection fail unless its TLS handshake agreed
// a hybrid post-quantum key exchange (MEDIAVAULT_POSTGRES_PQC=require).
func RequirePQC() PostgresOption {
	return func(o *pgOptions) { o.requirePQC = true }
}

// ErrNotPostQuantum is returned when RequirePQC is set and the server
// did not agree a post-quantum key exchange (or the connection has no
// TLS at all).
var ErrNotPostQuantum = errors.New("postgres connection is not post-quantum")

// applyTLS sets the offered groups on cfg's TLS settings (the first try
// and every fallback) and, with RequirePQC, checks each new connection.
func applyTLS(cfg *pgconn.Config, o pgOptions) {
	set := func(t *tls.Config) {
		if t != nil {
			t.CurvePreferences = slices.Clone(tlsGroups)
			t.MinVersion = max(t.MinVersion, tls.VersionTLS12)
		}
	}
	set(cfg.TLSConfig)
	for _, fb := range cfg.Fallbacks {
		set(fb.TLSConfig)
	}
	if !o.requirePQC {
		return
	}
	prev := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, pc *pgconn.PgConn) error {
		if info := tlsInfoOf(pc); !info.PostQuantum {
			return fmt.Errorf("%w: %s; list X25519MLKEM768 in the server's ssl_groups (Postgres 18) and use sslmode=verify-full, or set MEDIAVAULT_POSTGRES_PQC=prefer", ErrNotPostQuantum, info)
		}
		if prev != nil {
			return prev(ctx, pc)
		}
		return nil
	}
}

// TLSInfo describes one Postgres connection's transport.
type TLSInfo struct {
	TLS         bool   // the connection is encrypted
	Group       string // the key exchange agreed, e.g. X25519MLKEM768
	PostQuantum bool   // Group is a hybrid post-quantum key exchange
}

func (i TLSInfo) String() string {
	if !i.TLS {
		return "no TLS"
	}
	return "key exchange " + i.Group
}

func tlsInfoOf(pc *pgconn.PgConn) TLSInfo {
	tc, ok := pc.Conn().(*tls.Conn)
	if !ok {
		return TLSInfo{}
	}
	st := tc.ConnectionState()
	return TLSInfo{TLS: true, Group: st.CurveID.String(), PostQuantum: slices.Contains(pqcGroups, st.CurveID)}
}

// PostgresTLS reports the transport of one of d's connections: the
// server logs it at start-up, so an operator sees whether the database
// link is post-quantum.
func PostgresTLS(ctx context.Context, d *sql.DB) (TLSInfo, error) {
	c, err := d.Conn(ctx)
	if err != nil {
		return TLSInfo{}, err
	}
	defer c.Close()
	var info TLSInfo
	err = c.Raw(func(dc any) error {
		pc, ok := dc.(*pgConn)
		if !ok {
			return errors.New("db: not a postgres connection")
		}
		info = tlsInfoOf(pc.Conn.Conn().PgConn())
		return nil
	})
	return info, err
}
