package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// secretName: a column named for a key (kek and dek included) or a
// secret.
func secretName(col string) bool {
	for _, w := range []string{"key", "kek", "dek", "secret"} {
		if strings.Contains(col, w) {
			return true
		}
	}
	return false
}

// wrappedColumns are the only byte columns allowed a name secretName
// matches: each holds a key wrapped under the key file, of exactly
// the size the schema's CHECK enforces.
var wrappedColumns = map[string]int{
	"library_keys.wrapped_kek": vault.WrappedKeySize,
	"blobs.wrapped_dek":        vault.WrappedKeySize,
}

// notSecretColumns hold no secret despite their names.
var notSecretColumns = map[string]string{
	"passkeys.public_key": "a passkey's public COSE key",
}

// rawKeyColumns still hold a raw key. Architecture section 3 deletes
// server_keys (its keys come from the key file's server secret); the
// audio core still reads it. The test fails once the column is gone, so
// the entry cannot outlive it.
var rawKeyColumns = map[string]bool{
	"server_keys.key": true,
}

// TestNoSecretColumns: no byte column keeps a key or a secret in the
// clear. A column named for one must be a wrap of the fixed size.
func TestNoSecretColumns(t *testing.T) {
	ctx := context.Background()
	d, err := OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var q string
	if DialectOf(d) == Postgres {
		q = `SELECT table_name || '.' || column_name FROM information_schema.columns
		     WHERE table_schema = current_schema() AND data_type = 'bytea'`
	} else {
		q = `SELECT m.name || '.' || c.name FROM sqlite_master m, pragma_table_info(m.name) c
		     WHERE m.type = 'table' AND upper(c.type) = 'BLOB'`
	}
	rows, err := d.QueryContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(cols)
	seenRaw := map[string]bool{}
	for _, c := range cols {
		_, col, _ := strings.Cut(c, ".")
		if !secretName(col) {
			continue
		}
		if _, ok := notSecretColumns[c]; ok {
			continue
		}
		if rawKeyColumns[c] {
			seenRaw[c] = true
			continue
		}
		size, ok := wrappedColumns[c]
		if !ok {
			t.Errorf("%s is a byte column named for a key or secret but not a wrapped one", c)
			continue
		}
		table, _, _ := strings.Cut(c, ".")
		check := fmt.Sprintf("CHECK (length(%s) = %d)", col, size)
		for _, dir := range []string{migrationDir(SQLite), migrationDir(Postgres)} {
			body, err := migrationFS.ReadFile(dir + "/0001_init.sql")
			if err != nil {
				t.Fatal(err)
			}
			_, def, _ := strings.Cut(string(body), "CREATE TABLE "+table+" (")
			def, _, _ = strings.Cut(def, ";")
			if !strings.Contains(def, check) {
				t.Errorf("%s: %s lacks %q", dir, c, check)
			}
		}
	}
	for c := range rawKeyColumns {
		if !seenRaw[c] {
			t.Errorf("%s is gone: drop it from rawKeyColumns", c)
		}
	}
}
