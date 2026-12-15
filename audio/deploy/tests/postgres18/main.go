//go:build postgres18 && cgo

// This test-only program checks the transport before sending SQL. It is not a
// general-purpose driver. The fixture supplies a private CA, a client identity
// and an OpenSSL policy restricted to a single group and signature algorithm.
package main

/*
#cgo CFLAGS: -I/usr/include/postgresql
#cgo LDFLAGS: -lpq -lssl -lcrypto
#include <stdlib.h>
#include <string.h>
#include <libpq-fe.h>
#include <openssl/ssl.h>

static int signed_ml65(X509 *cert) {
    int nid = OBJ_txt2nid("ML-DSA-65");
    return cert && nid != NID_undef && X509_get_signature_nid(cert) == nid &&
        EVP_PKEY_is_a(X509_get0_pubkey(cert), "ML-DSA-65");
}

static const char *policy(PGconn *conn) {
    SSL *s = PQsslStruct(conn, "OpenSSL");
    if (!s || SSL_version(s) != TLS1_3_VERSION || SSL_session_reused(s))
        return "expected fresh TLS 1.3";
    const char *group = SSL_get0_group_name(s);
    if (!group || strcmp(group, "X25519MLKEM768"))
        return "missing required hybrid group";
    STACK_OF(X509) *chain = SSL_get0_verified_chain(s);
    if (SSL_get_verify_result(s) != X509_V_OK || !chain || sk_X509_num(chain) < 2)
        return "missing verified server chain";
    for (int i = 0; i < sk_X509_num(chain); i++)
        if (!signed_ml65(sk_X509_value(chain, i)))
            return "unexpected server chain key or signature";
    if (!signed_ml65(SSL_get_certificate(s)))
        return "unexpected client key or signature";
    return NULL;
}
*/
import "C"

import (
	"fmt"
	"os"
	"unsafe"
)

const options = "connect_timeout=5 sslmode=verify-full sslcertmode=require gssencmode=disable ssl_min_protocol_version=TLSv1.3 ssl_max_protocol_version=TLSv1.3"

func connect() (*C.PGconn, error) {
	params := C.CString(options)
	defer C.free(unsafe.Pointer(params))
	c := C.PQconnectdb(params)
	if c == nil {
		return nil, fmt.Errorf("libpq allocation failed")
	}
	if C.PQstatus(c) != C.CONNECTION_OK {
		err := fmt.Errorf("connect: %s", C.GoString(C.PQerrorMessage(c)))
		C.PQfinish(c)
		return nil, err
	}
	if failure := C.policy(c); failure != nil {
		C.PQfinish(c)
		return nil, fmt.Errorf("transport: %s", C.GoString(failure))
	}
	return c, nil
}

// Only fixed SQL from this file is used. Check the server's view of the
// authenticated client as well as the client's view of the server.
func query(c *C.PGconn, sql string, want string) error {
	q := C.CString(sql)
	defer C.free(unsafe.Pointer(q))
	result := C.PQexec(c, q)
	if result == nil {
		return fmt.Errorf("libpq failed: %s", C.GoString(C.PQerrorMessage(c)))
	}
	defer C.PQclear(result)
	status := C.PQresultStatus(result)
	if want == "" && status == C.PGRES_COMMAND_OK {
		return nil
	}
	if status != C.PGRES_TUPLES_OK || C.PQntuples(result) != 1 || C.PQnfields(result) != 1 {
		return fmt.Errorf("unexpected result: %s", C.GoString(C.PQresultErrorMessage(result)))
	}
	if got := C.GoString(C.PQgetvalue(result, 0, 0)); got != want {
		return fmt.Errorf("got %q, want %q", got, want)
	}
	return nil
}

func run() error {
	fmt.Printf("libpq version %d\n", C.PQlibVersion())
	if C.PQlibVersion()/10000 < 18 {
		return fmt.Errorf("want libpq 18 or newer")
	}
	const size = 2
	pool := make(chan *C.PGconn, size)
	for range size {
		c, err := connect()
		if err != nil {
			return err
		}
		defer C.PQfinish(c)
		pool <- c
	}
	for i := range size * 2 {
		c := <-pool
		if C.PQserverVersion(c)/10000 != 18 || C.PQtransactionStatus(c) != C.PQTRANS_IDLE {
			return fmt.Errorf("expected PostgreSQL 18 with idle transaction")
		}
		if err := query(c, "BEGIN", ""); err != nil {
			return err
		}
		if err := query(c, "SELECT 6*7 FROM pg_stat_ssl WHERE pid=pg_backend_pid() AND ssl AND version='TLSv1.3' AND client_dn='/CN=reviewer' AND current_user='reviewer'", "42"); err != nil {
			return err
		}
		end := "ROLLBACK"
		if i >= size {
			end = "COMMIT"
		}
		if err := query(c, end, ""); err != nil {
			return err
		}
		pool <- c
	}
	fmt.Println("PostgreSQL 18, TLS 1.3, X25519MLKEM768, ML-DSA-65 mTLS: two fresh sessions, two reuses, rollback and commit passed")
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
