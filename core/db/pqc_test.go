package db

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPostgresTLSEnv names a Postgres 18 server with TLS on, reached with
// sslmode=require, as a superuser: TestPostgresPQC changes its ssl_groups.
const TestPostgresTLSEnv = "MEDIAVAULT_TEST_POSTGRES_TLS_URL"

// TestPostgresPQC: against a server whose ssl_groups lists the hybrid
// X25519MLKEM768, every connection agrees it, with or without RequirePQC;
// against one offering only X25519, a connection still opens by default
// (and says it is not post-quantum) but RequirePQC refuses it, as it
// refuses a plain-text connection.
func TestPostgresPQC(t *testing.T) {
	url := os.Getenv(TestPostgresTLSEnv)
	if url == "" {
		t.Skip("environment: " + TestPostgresTLSEnv + " not set")
	}
	ctx := context.Background()
	admin, err := OpenPostgresExisting(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	groups := func(g string) {
		t.Helper()
		if _, err := admin.ExecContext(ctx, `ALTER SYSTEM SET ssl_groups = '`+g+`'`); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(ctx, `SELECT pg_reload_conf()`); err != nil {
			t.Fatal(err)
		}
		// The reload is asynchronous: wait for the setting to show.
		for range 100 {
			var cur string
			if err := admin.QueryRowContext(ctx, `SELECT current_setting('ssl_groups')`).Scan(&cur); err == nil && cur == g {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("ssl_groups did not become %s", g)
	}
	defer func() {
		_, _ = admin.ExecContext(ctx, `ALTER SYSTEM RESET ssl_groups`)
		_, _ = admin.ExecContext(ctx, `SELECT pg_reload_conf()`)
	}()
	check := func(url string, opts []PostgresOption, wantPQ bool, wantGroup string) {
		t.Helper()
		d, err := OpenPostgresExisting(ctx, url, opts...)
		if wantGroup == "" {
			if !errors.Is(err, ErrNotPostQuantum) {
				t.Errorf("RequirePQC opened a non post-quantum connection: %v", err)
			}
			if d != nil {
				d.Close()
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		info, err := PostgresTLS(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		if !info.TLS || info.PostQuantum != wantPQ || info.Group != wantGroup {
			t.Errorf("%d options: %+v, want group %s", len(opts), info, wantGroup)
		}
	}
	require := []PostgresOption{RequirePQC()}

	groups("X25519MLKEM768:X25519")
	// A fresh connection each time: the handshake happens at connect.
	check(url, nil, true, "X25519MLKEM768")
	check(url, require, true, "X25519MLKEM768")

	groups("X25519")
	check(url, nil, false, "X25519")
	check(url, require, false, "")

	plain := strings.Replace(url, "sslmode=require", "sslmode=disable", 1)
	if plain == url {
		t.Fatalf("%s must carry sslmode=require", TestPostgresTLSEnv)
	}
	check(plain, require, false, "")
	d, err := OpenPostgresExisting(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if info, err := PostgresTLS(ctx, d); err != nil || info.TLS || info.PostQuantum {
		t.Errorf("plain text connection reported %+v, %v", info, err)
	}
}
