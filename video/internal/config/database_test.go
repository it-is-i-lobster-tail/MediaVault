package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadDB is loadDatabase as the server's Load calls it, its errors joined.
func loadDB(getenv func(string) string) (Database, error) {
	var errs []error
	d := loadDatabase(func(k string) string { return strings.TrimSpace(getenv(k)) }, getenv, func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	})
	return d, errors.Join(errs...)
}

func TestLoadDatabase(t *testing.T) {
	url := filepath.Join(t.TempDir(), "pg-url")
	if err := os.WriteFile(url, []byte("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pg := map[string]string{"MEDIAVAULT_DATABASE": "postgres", "MEDIAVAULT_POSTGRES_URL_FILE": url}
	with := func(base map[string]string, kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		name    string
		env     map[string]string
		want    Database
		wantErr string // a variable the error must name; "" for none
	}{
		{"default sqlite", nil, Database{Kind: DatabaseSQLite, PQC: PQCPrefer}, ""},
		{"postgres", pg, Database{Kind: DatabasePostgres, PostgresURL: NewSecret("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full"), PQC: PQCPrefer}, ""},
		{"postgres upper case", with(pg, "MEDIAVAULT_DATABASE", "Postgres"), Database{Kind: DatabasePostgres, PostgresURL: NewSecret("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full"), PQC: PQCPrefer}, ""},
		{"pqc prefer", with(pg, "MEDIAVAULT_POSTGRES_PQC", "prefer"), Database{Kind: DatabasePostgres, PostgresURL: NewSecret("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full"), PQC: PQCPrefer}, ""},
		{"pqc require", with(pg, "MEDIAVAULT_POSTGRES_PQC", "require"), Database{Kind: DatabasePostgres, PostgresURL: NewSecret("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full"), PQC: PQCRequire}, ""},
		{"pqc unknown", with(pg, "MEDIAVAULT_POSTGRES_PQC", "always"), Database{}, "MEDIAVAULT_POSTGRES_PQC"},
		{"pqc require with sqlite", map[string]string{"MEDIAVAULT_POSTGRES_PQC": "require"}, Database{}, "MEDIAVAULT_POSTGRES_PQC"},
		{"unknown kind", map[string]string{"MEDIAVAULT_DATABASE": "mysql"}, Database{}, "MEDIAVAULT_DATABASE"},
		{"postgres without url", map[string]string{"MEDIAVAULT_DATABASE": "postgres"}, Database{}, "MEDIAVAULT_POSTGRES_URL_FILE"},
		{"url with sqlite", map[string]string{"MEDIAVAULT_POSTGRES_URL_FILE": url}, Database{}, "MEDIAVAULT_POSTGRES_URL_FILE"},
		{"plain url refused", with(pg, "MEDIAVAULT_POSTGRES_URL", "postgres://x"), Database{}, "MEDIAVAULT_POSTGRES_URL"},
		{"missing url file", with(pg, "MEDIAVAULT_POSTGRES_URL_FILE", url+".nope"), Database{}, "MEDIAVAULT_POSTGRES_URL_FILE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := loadDB(func(k string) string { return c.env[k] })
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one naming %s", err, c.wantErr)
				}
				if strings.Contains(err.Error(), "pw9f3x") {
					t.Errorf("error shows the connection string: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != c.want.Kind || got.PQC != c.want.PQC || !got.PostgresURL.Equal(c.want.PostgresURL) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}
