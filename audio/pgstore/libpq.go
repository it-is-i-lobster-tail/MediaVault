//go:build postgres18 && cgo

package pgstore

/*
#cgo CFLAGS: -I/usr/include/postgresql
#cgo LDFLAGS: -lpq -lssl -lcrypto
#include <stdlib.h>
#include <string.h>
#include <libpq-fe.h>
#include <openssl/ssl.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>
#include <fcntl.h>
static int duplicate(int fd){return fcntl(fd,F_DUPFD_CLOEXEC,0);}

static int signed_ml65(X509 *cert) {
    int nid = OBJ_txt2nid("ML-DSA-65");
    return cert && nid != NID_undef && X509_get_signature_nid(cert) == nid &&
        EVP_PKEY_is_a(X509_get0_pubkey(cert), "ML-DSA-65") &&
        X509_cmp_current_time(X509_get0_notAfter(cert)) > 0 &&
        X509_cmp_current_time(X509_get0_notBefore(cert)) < 0;
}
static int verified(PGconn *conn) {
    SSL *s = PQsslStruct(conn, "OpenSSL");
    if (!s || SSL_version(s) != TLS1_3_VERSION || SSL_session_reused(s)) return 0;
    const char *group = SSL_get0_group_name(s);
    if (!group || strcmp(group, "X25519MLKEM768")) return 0;
    STACK_OF(X509) *chain = SSL_get0_verified_chain(s);
    if (SSL_get_verify_result(s) != X509_V_OK || !chain || sk_X509_num(chain)<2) return 0;
    for (int i=0; i<sk_X509_num(chain); i++) if (!signed_ml65(sk_X509_value(chain,i))) return 0;
    return signed_ml65(SSL_get_certificate(s));
}
static void interrupt(int fd) {shutdown(fd,SHUT_RDWR);}
static char *state(PGresult *r){return PQresultErrorField(r,PG_DIAG_SQLSTATE);}
static char *position(PGresult *r){return PQresultErrorField(r,PG_DIAG_STATEMENT_POSITION);}
static char *detail(PGresult *r){return PQresultErrorField(r,PG_DIAG_MESSAGE_PRIMARY);}
static PGresult *bound(PGconn *c,const char *q,int n,char **args){
    return PQexecParams(c,q,n,NULL,(const char *const *)args,NULL,NULL,0);
}
*/
import "C"

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

type connector struct {
	cfg     Config
	reader  bool
	onLoss  func()
	claimed atomic.Bool
}
type conn struct {
	db     *C.PGconn
	owner  *connector
	fenced atomic.Bool
	lease  bool
	once   sync.Once
}
type tx struct{ c *conn }
type statement struct {
	c *conn
	q string
}
type result struct{ n, id int64 }

func (r result) RowsAffected() (int64, error) { return r.n, nil }
func (r result) LastInsertId() (int64, error) { return r.id, nil }

type pgdriver struct{}

func (pgdriver) Open(string) (driver.Conn, error) { return nil, errors.New("use pgstore.Open") }
func (*connector) Driver() driver.Driver          { return pgdriver{} }
func init() {
	connect = func(c Config, rd bool, onLoss func()) (*sql.DB, error) {
		return sql.OpenDB(&connector{cfg: c, reader: rd, onLoss: onLoss}), nil
	}
}

func (p *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if !p.reader && !p.claimed.CompareAndSwap(false, true) {
		return nil, ErrFenced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if C.PQlibVersion() < 180000 {
		return nil, errors.New("libpq 18+ required")
	}
	// No PG environment overrides, fallback targets, plaintext passwords or
	// server-side connection options may supplement the validated configuration.
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if strings.HasPrefix(name, "PG") && name != "PGDATA" && name != "PG_MAJOR" && name != "PG_VERSION" && name != "PG_SHA256" {
			return nil, fmt.Errorf("unexpected libpq environment variable %s", name)
		}
	}
	v := p.cfg
	opt := fmt.Sprintf("host='%s' port=%d user='%s' dbname='%s' sslrootcert='%s' sslcert='%s' sslkey='%s' sslmode=verify-full sslcertmode=require gssencmode=disable ssl_min_protocol_version=TLSv1.3 ssl_max_protocol_version=TLSv1.3 connect_timeout=5 tcp_user_timeout=12000 require_auth=none application_name=neptone options='-csearch_path=neptone,pg_catalog -cstatement_timeout=60000 -clock_timeout=5000 -cidle_in_transaction_session_timeout=60000'", v.Host, v.Port, v.User, v.Database, v.RootCA, v.Certificate, v.Key)
	dsn := C.CString(opt)
	defer C.free(unsafe.Pointer(dsn))
	db := C.PQconnectdb(dsn)
	if db == nil {
		return nil, errors.New("libpq allocation failed")
	}
	c := &conn{db: db, owner: p}
	success := false
	defer func() {
		if !success {
			c.Close()
		}
	}()
	if C.PQstatus(db) != C.CONNECTION_OK {
		return nil, errors.New("PostgreSQL certificate connection refused")
	}
	if C.PQserverVersion(db)/10000 != 18 || C.verified(db) != 1 {
		return nil, errors.New("PostgreSQL 18 requires verified ML-DSA-65 mutual TLS 1.3 with X25519MLKEM768")
	}
	r, e := c.run(ctx, "SELECT ssl AND version='TLSv1.3' AND client_dn IS NOT NULL AND NOT pg_is_in_recovery() FROM pg_stat_ssl WHERE pid=pg_backend_pid()", nil)
	if e != nil {
		return nil, e
	}
	if !trueResult(r) {
		return nil, errors.New("PostgreSQL requires a writable primary and client certificate authentication")
	}
	if p.reader {
		if _, err := c.exec(ctx, "SET default_transaction_read_only=on", nil); err != nil {
			return nil, err
		}
	} else {
		// Shared membership excludes legacy writers, offline operations and
		// schema changes without electing an application primary.
		claim := "SELECT pg_try_advisory_lock(709825916427031001)"
		if v.ActiveActive {
			claim = "SELECT pg_try_advisory_lock_shared(709825916427031001)"
		}
		r, e = c.run(ctx, claim, nil)
		if e != nil {
			return nil, e
		}
		if !trueResult(r) {
			return nil, ErrInUse
		}
		c.lease = true
	}
	success = true
	return c, nil
}
func trueResult(r *C.PGresult) bool {
	defer C.PQclear(r)
	return C.PQntuples(r) == 1 && C.GoString(C.PQgetvalue(r, 0, 0)) == "t"
}
func (c *conn) lose() {
	if !c.fenced.Swap(true) && c.lease && c.owner.onLoss != nil {
		c.owner.onLoss()
	}
}
func (c *conn) Close() error { c.once.Do(func() { c.lose(); C.PQfinish(c.db) }); return nil }
func (c *conn) IsValid() bool {
	return !c.fenced.Load() && C.PQstatus(c.db) == C.CONNECTION_OK && C.PQtransactionStatus(c.db) == C.PQTRANS_IDLE
}

// Pair Validator with SessionResetter so database/sql can roll back a
// cancelled transaction without discarding a healthy exclusive writer.
func (c *conn) ResetSession(_ context.Context) error {
	if !c.IsValid() {
		c.lose()
		return driver.ErrBadConn
	}
	return nil
}
func (c *conn) Ping(ctx context.Context) error        { _, err := c.exec(ctx, "SELECT 1", nil); return err }
func (c *conn) Prepare(q string) (driver.Stmt, error) { return &statement{c, q}, nil }
func (s *statement) Close() error                     { return nil }
func (s *statement) NumInput() int                    { return -1 }
func named(values []driver.Value) []driver.NamedValue {
	a := make([]driver.NamedValue, len(values))
	for i, v := range values {
		a[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return a
}
func (s *statement) Exec(v []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(v))
}
func (s *statement) Query(v []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(v))
}
func (s *statement) ExecContext(ctx context.Context, v []driver.NamedValue) (driver.Result, error) {
	return s.c.ExecContext(ctx, s.q, v)
}
func (s *statement) QueryContext(ctx context.Context, v []driver.NamedValue) (driver.Rows, error) {
	return s.c.QueryContext(ctx, s.q, v)
}
func (c *conn) Begin() (driver.Tx, error) { return c.BeginTx(context.Background(), driver.TxOptions{}) }
func (c *conn) BeginTx(ctx context.Context, opt driver.TxOptions) (driver.Tx, error) {
	if opt.Isolation != 0 {
		return nil, errors.New("unsupported isolation level")
	}
	q := "BEGIN"
	if opt.ReadOnly || c.owner.reader {
		q += " ISOLATION LEVEL REPEATABLE READ READ ONLY"
	}
	_, e := c.exec(ctx, q, nil)
	if e != nil {
		return nil, e
	}
	return tx{c}, nil
}
func (t tx) Commit() error {
	if C.PQtransactionStatus(t.c.db) == C.PQTRANS_INERROR {
		_ = t.Rollback()
		return errors.New("aborted PostgreSQL transaction")
	}
	_, e := t.c.exec(context.Background(), "COMMIT", nil)
	return e
}
func (t tx) Rollback() error { _, e := t.c.exec(context.Background(), "ROLLBACK", nil); return e }

// run binds values exclusively through libpq's extended query protocol. SQL
// without parameters is also used for trusted multi-statement schema DDL.
func (c *conn) run(ctx context.Context, q string, args []driver.NamedValue) (*C.PGresult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.fenced.Load() {
		return nil, ErrFenced
	}
	if C.verified(c.db) != 1 {
		c.lose()
		return nil, errors.New("expired PostgreSQL identity")
	}
	if strings.IndexByte(q, 0) >= 0 {
		return nil, errors.New("NUL in SQL")
	}
	cq := C.CString(q)
	defer C.free(unsafe.Pointer(cq))
	var ptr **C.char
	if len(args) > 0 {
		if len(args) > 65535 {
			return nil, errors.New("too many SQL parameters")
		}
		mem := C.calloc(C.size_t(len(args)), C.size_t(unsafe.Sizeof(ptr)))
		if mem == nil {
			return nil, errors.New("allocation failed")
		}
		defer C.free(mem)
		ptr = (**C.char)(mem)
		vals := unsafe.Slice(ptr, len(args))
		defer func() {
			for _, a := range vals {
				C.free(unsafe.Pointer(a))
			}
		}()
		for i, a := range args {
			if a.Name != "" {
				return nil, errors.New("named parameters unsupported")
			}
			var text string
			switch v := a.Value.(type) {
			case nil:
				continue
			case bool:
				if v {
					text = "1"
				} else {
					text = "0"
				}
			case int64:
				text = strconv.FormatInt(v, 10)
			case float64:
				text = strconv.FormatFloat(v, 'g', -1, 64)
			case []byte:
				if v == nil {
					continue
				}
				text = "\\x" + hex.EncodeToString(v)
			case string:
				if strings.IndexByte(v, 0) >= 0 {
					return nil, errors.New("NUL in PostgreSQL text")
				}
				text = v
			default:
				return nil, fmt.Errorf("unsupported parameter %T", v)
			}
			vals[i] = C.CString(text)
		}
	}
	// Avoid a separate cancellation connection. Only the query owner touches
	// PGconn. On cancellation close the transport and never reuse this session.
	// On the sole writer, honor request cancellation between statements
	// and roll back at the transaction boundary. A client disconnect must
	// not terminate the lease for other users. Server timeouts bound each call.
	var done chan struct{}
	var stop func() bool
	if c.owner.reader && ctx.Done() != nil {
		// Hold a separate descriptor for this socket. A descriptor released by
		// libpq on failure can otherwise be reused by an unrelated connection.
		fd := C.duplicate(C.PQsocket(c.db))
		if fd < 0 {
			return nil, errors.New("PostgreSQL descriptor unavailable")
		}
		defer C.close(fd)
		done = make(chan struct{})
		stop = context.AfterFunc(ctx, func() { C.interrupt(fd); close(done) })
	}
	var r *C.PGresult
	if len(args) > 0 {
		r = C.bound(c.db, cq, C.int(len(args)), ptr)
	} else {
		r = C.PQexec(c.db, cq)
	}
	if stop != nil && !stop() {
		<-done
		c.lose()
		if r != nil {
			C.PQclear(r)
		}
		return nil, ctx.Err()
	}
	if r == nil || C.PQstatus(c.db) != C.CONNECTION_OK {
		if r != nil {
			C.PQclear(r)
		}
		c.lose()
		return nil, ErrFenced
	}
	if s := C.PQresultStatus(r); s != C.PGRES_TUPLES_OK && s != C.PGRES_COMMAND_OK {
		state := C.GoString(C.state(r))
		pos := C.GoString(C.position(r))
		if debugStatement != nil {
			debugStatement(q, C.GoString(C.detail(r)))
		}
		C.PQclear(r)
		return nil, fmt.Errorf("PostgreSQL SQLSTATE %s at %s", state, pos)
	}
	return r, nil
}

var debugStatement func(string, string)

func (c *conn) exec(ctx context.Context, q string, v []driver.NamedValue) (driver.Result, error) {
	r, e := c.run(ctx, q, v)
	if e != nil {
		return nil, e
	}
	defer C.PQclear(r)
	n, _ := strconv.ParseInt(C.GoString(C.PQcmdTuples(r)), 10, 64)
	var id int64
	if C.PQntuples(r) > 0 && C.PQnfields(r) == 1 {
		id, _ = strconv.ParseInt(C.GoString(C.PQgetvalue(r, 0, 0)), 10, 64)
	}
	return result{n, id}, nil
}
func (c *conn) ExecContext(ctx context.Context, q string, v []driver.NamedValue) (driver.Result, error) {
	sql, parameters, err := bind(q, v)
	if err != nil {
		return nil, err
	}
	return c.exec(ctx, sql, parameters)
}
func (c *conn) QueryContext(ctx context.Context, q string, v []driver.NamedValue) (driver.Rows, error) {
	sql, parameters, err := bind(q, v)
	if err != nil {
		return nil, err
	}
	r, e := c.run(ctx, sql, parameters)
	if e != nil {
		return nil, e
	}
	cols := make([]string, C.PQnfields(r))
	for i := range cols {
		cols[i] = C.GoString(C.PQfname(r, C.int(i)))
	}
	return &rows{r: r, cols: cols}, nil
}

type rows struct {
	r     *C.PGresult
	cols  []string
	index C.int
}

func (r *rows) Columns() []string { return r.cols }
func (r *rows) Close() error {
	if r.r != nil {
		C.PQclear(r.r)
		r.r = nil
	}
	return nil
}
func (r *rows) Next(values []driver.Value) error {
	if r.index >= C.PQntuples(r.r) {
		return io.EOF
	}
	for i := range values {
		col := C.int(i)
		if C.PQgetisnull(r.r, r.index, col) != 0 {
			values[i] = nil
			continue
		}
		s := C.GoStringN(C.PQgetvalue(r.r, r.index, col), C.PQgetlength(r.r, r.index, col))
		var e error
		switch C.PQftype(r.r, col) {
		case 16:
			values[i] = s == "t"
		case 17:
			if !strings.HasPrefix(s, "\\x") {
				return errors.New("PostgreSQL bytea must use hex")
			}
			values[i], e = hex.DecodeString(s[2:])
		case 20, 21, 23:
			values[i], e = strconv.ParseInt(s, 10, 64)
		case 700, 701:
			values[i], e = strconv.ParseFloat(s, 64)
		default:
			values[i] = s
		}
		if e != nil {
			return e
		}
	}
	r.index++
	return nil
}
