package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDatabase(t *testing.T) {
	url := filepath.Join(t.TempDir(), "pg-url")
	if err := os.WriteFile(url, []byte("postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pg := map[string]string{"CUEMARKD_DATABASE": "postgres", "CUEMARKD_POSTGRES_URL_FILE": url}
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
		{"postgres", pg, Database{Kind: DatabasePostgres, PostgresURL: "postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full", PQC: PQCPrefer}, ""},
		{"postgres upper case", with(pg, "CUEMARKD_DATABASE", "Postgres"), Database{Kind: DatabasePostgres, PostgresURL: "postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full", PQC: PQCPrefer}, ""},
		{"pqc prefer", with(pg, "CUEMARKD_POSTGRES_PQC", "prefer"), Database{Kind: DatabasePostgres, PostgresURL: "postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full", PQC: PQCPrefer}, ""},
		{"pqc require", with(pg, "CUEMARKD_POSTGRES_PQC", "require"), Database{Kind: DatabasePostgres, PostgresURL: "postgres://u:pw9f3x@db.example.com/cm?sslmode=verify-full", PQC: PQCRequire}, ""},
		{"pqc unknown", with(pg, "CUEMARKD_POSTGRES_PQC", "always"), Database{}, "CUEMARKD_POSTGRES_PQC"},
		{"pqc require with sqlite", map[string]string{"CUEMARKD_POSTGRES_PQC": "require"}, Database{}, "CUEMARKD_POSTGRES_PQC"},
		{"unknown kind", map[string]string{"CUEMARKD_DATABASE": "mysql"}, Database{}, "CUEMARKD_DATABASE"},
		{"postgres without url", map[string]string{"CUEMARKD_DATABASE": "postgres"}, Database{}, "CUEMARKD_POSTGRES_URL_FILE"},
		{"url with sqlite", map[string]string{"CUEMARKD_POSTGRES_URL_FILE": url}, Database{}, "CUEMARKD_POSTGRES_URL_FILE"},
		{"plain url refused", with(pg, "CUEMARKD_POSTGRES_URL", "postgres://x"), Database{}, "CUEMARKD_POSTGRES_URL"},
		{"missing url file", with(pg, "CUEMARKD_POSTGRES_URL_FILE", url+".nope"), Database{}, "CUEMARKD_POSTGRES_URL_FILE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := LoadDatabase(func(k string) string { return c.env[k] })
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
			if got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}
