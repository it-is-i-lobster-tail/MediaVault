package config

import (
	"errors"
	"log/slog"
	"strings"
)

// Database kinds (MEDIAVAULT_DATABASE).
const (
	DatabaseSQLite   = "sqlite"
	DatabasePostgres = "postgres"
)

// Database says where MediaVault keeps its metadata: a SQLite file in the
// data directory (the default), or an external Postgres database. Artwork,
// subtitle caches and generated keys stay in the data directory either way.
type Database struct {
	// Kind is DatabaseSQLite or DatabasePostgres (MEDIAVAULT_DATABASE).
	Kind string
	// PostgresURL is the Postgres connection string (a postgres:// URL or
	// key=value string), from MEDIAVAULT_POSTGRES_URL_FILE: it usually holds
	// the password, so it is a secret. Set exactly when Kind is postgres.
	PostgresURL Secret
	// PQC is MEDIAVAULT_POSTGRES_PQC: PQCPrefer (the default; the hybrid
	// post-quantum key exchanges are offered first) or PQCRequire (a
	// Postgres connection whose TLS did not agree one is refused).
	PQC string
}

// Post-quantum TLS policies (MEDIAVAULT_POSTGRES_PQC).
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
		slog.Bool("postgres_url_set", d.PostgresURL.IsSet()),
		slog.String("postgres_pqc", d.PQC),
	)
}

// LoadDatabase reads MEDIAVAULT_DATABASE, MEDIAVAULT_POSTGRES_URL_FILE and
// MEDIAVAULT_POSTGRES_PQC. The
// server and `mediavault-video backup` both use it.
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
	switch k := strings.ToLower(get("MEDIAVAULT_DATABASE")); k {
	case "", DatabaseSQLite:
		d.Kind = DatabaseSQLite
	case DatabasePostgres:
		d.Kind = DatabasePostgres
	default:
		add(errf("MEDIAVAULT_DATABASE", "want sqlite or postgres, got %q", k))
	}
	if getenv("MEDIAVAULT_POSTGRES_URL") != "" {
		add(errf("MEDIAVAULT_POSTGRES_URL", "not supported: put the connection string in a file and set MEDIAVAULT_POSTGRES_URL_FILE"))
	}
	f := get("MEDIAVAULT_POSTGRES_URL_FILE")
	switch {
	case f != "" && d.Kind == DatabaseSQLite:
		add(errf("MEDIAVAULT_POSTGRES_URL_FILE", "set, but MEDIAVAULT_DATABASE is not postgres"))
	case f == "" && d.Kind == DatabasePostgres:
		add(errf("MEDIAVAULT_POSTGRES_URL_FILE", "required with MEDIAVAULT_DATABASE=postgres"))
	case f != "":
		s, err := readSecret(f)
		if err != nil {
			add(errf("MEDIAVAULT_POSTGRES_URL_FILE", "%v", err))
			break
		}
		d.PostgresURL = NewSecret(s)
	}
	switch p := strings.ToLower(get("MEDIAVAULT_POSTGRES_PQC")); {
	case p == "" || p == PQCPrefer:
		d.PQC = PQCPrefer
	case p == PQCRequire && d.Kind == DatabasePostgres:
		d.PQC = PQCRequire
	case p == PQCRequire:
		add(errf("MEDIAVAULT_POSTGRES_PQC", "set, but MEDIAVAULT_DATABASE is not postgres"))
	default:
		add(errf("MEDIAVAULT_POSTGRES_PQC", "want prefer or require, got %q", p))
	}
	return d
}
