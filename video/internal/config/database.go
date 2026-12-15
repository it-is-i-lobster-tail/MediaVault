package config

import (
	"errors"
	"log/slog"
	"strings"
)

// Database kinds (CUEMARKD_DATABASE).
const (
	DatabaseSQLite   = "sqlite"
	DatabasePostgres = "postgres"
)

// Database says where cuemarkd keeps its metadata: a SQLite file in the
// data directory (the default), or an external Postgres database. Artwork,
// subtitle caches and generated keys stay in the data directory either way.
type Database struct {
	// Kind is DatabaseSQLite or DatabasePostgres (CUEMARKD_DATABASE).
	Kind string
	// PostgresURL is the Postgres connection string (a postgres:// URL or
	// key=value string), from CUEMARKD_POSTGRES_URL_FILE: it usually holds
	// the password, so it is a secret. Set exactly when Kind is postgres.
	PostgresURL Secret
	// PQC is CUEMARKD_POSTGRES_PQC: PQCPrefer (the default; the hybrid
	// post-quantum key exchanges are offered first) or PQCRequire (a
	// Postgres connection whose TLS did not agree one is refused).
	PQC string
}

// Post-quantum TLS policies (CUEMARKD_POSTGRES_PQC).
const (
	PQCPrefer  = "prefer"
	PQCRequire = "require"
)

// RequirePQC reports whether Postgres connections must be post-quantum.
func (d Database) RequirePQC() bool { return d.PQC == PQCRequire }

// LogValue prints the database settings without the connection string.
func (d Database) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("kind", d.Kind),
		slog.Bool("postgres_url_set", d.PostgresURL != ""),
		slog.String("postgres_pqc", d.PQC),
	)
}

// LoadDatabase reads CUEMARKD_DATABASE, CUEMARKD_POSTGRES_URL_FILE and
// CUEMARKD_POSTGRES_PQC. The
// server and `cuemarkd backup` both use it.
func LoadDatabase(getenv func(string) string) (Database, error) {
	var errs []error
	d := loadDatabase(func(k string) string { return strings.TrimSpace(getenv(k)) }, getenv, func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	})
	return d, errors.Join(errs...)
}

func loadDatabase(get, getenv func(string) string, add func(error)) Database {
	var d Database
	switch k := strings.ToLower(get("CUEMARKD_DATABASE")); k {
	case "", DatabaseSQLite:
		d.Kind = DatabaseSQLite
	case DatabasePostgres:
		d.Kind = DatabasePostgres
	default:
		add(errf("CUEMARKD_DATABASE", "want sqlite or postgres, got %q", k))
	}
	if getenv("CUEMARKD_POSTGRES_URL") != "" {
		add(errf("CUEMARKD_POSTGRES_URL", "not supported: put the connection string in a file and set CUEMARKD_POSTGRES_URL_FILE"))
	}
	f := get("CUEMARKD_POSTGRES_URL_FILE")
	switch {
	case f != "" && d.Kind == DatabaseSQLite:
		add(errf("CUEMARKD_POSTGRES_URL_FILE", "set, but CUEMARKD_DATABASE is not postgres"))
	case f == "" && d.Kind == DatabasePostgres:
		add(errf("CUEMARKD_POSTGRES_URL_FILE", "required with CUEMARKD_DATABASE=postgres"))
	case f != "":
		s, err := readSecret(f)
		if err != nil {
			add(errf("CUEMARKD_POSTGRES_URL_FILE", "%v", err))
			break
		}
		d.PostgresURL = Secret(s)
	}
	switch p := strings.ToLower(get("CUEMARKD_POSTGRES_PQC")); {
	case p == "" || p == PQCPrefer:
		d.PQC = PQCPrefer
	case p == PQCRequire && d.Kind == DatabasePostgres:
		d.PQC = PQCRequire
	case p == PQCRequire:
		add(errf("CUEMARKD_POSTGRES_PQC", "set, but CUEMARKD_DATABASE is not postgres"))
	default:
		add(errf("CUEMARKD_POSTGRES_PQC", "want prefer or require, got %q", p))
	}
	return d
}
