// Package pgstore supplies the optional PostgreSQL 18 database/sql backend.
// The SQLite-only binary accepts no PostgreSQL configuration.
package pgstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Engine       string `json:"engine"`
	Host         string `json:"host,omitempty"`
	Port         int    `json:"port,omitempty"`
	Database     string `json:"database,omitempty"`
	User         string `json:"user,omitempty"`
	RootCA       string `json:"root_ca,omitempty"`
	Certificate  string `json:"certificate,omitempty"`
	Key          string `json:"key,omitempty"`
	Readers      int    `json:"readers,omitempty"`
	Standby      bool   `json:"standby,omitempty"`
	ActiveActive bool   `json:"active_active,omitempty"`
}

// Omitting storage preserves the original SQLite configuration. Once the
// section is present it must name its engine explicitly.
func (c *Config) UnmarshalJSON(raw []byte) error {
	type settings Config
	var v settings
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return err
	}
	if v.Engine == "" {
		return errors.New("storage.engine must be sqlite or postgresql")
	}
	next := Config(v)
	if err := next.Validate(); err != nil {
		return err
	}
	*c = next
	return nil
}

func (c Config) PostgreSQL() bool { return c.Engine == "postgresql" }

var ident = regexp.MustCompile("^[a-z][a-z0-9_]{0,62}$")
var hostname = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9.-]{0,251}[a-zA-Z0-9]$")

func (c Config) Validate() error {
	if c.Engine == "" || c.Engine == "sqlite" {
		c.Engine = ""
		if c != (Config{}) {
			return errors.New("PostgreSQL options require storage.engine=postgresql")
		}
		return nil
	}
	if c.ActiveActive && c.Standby {
		return errors.New("storage.active_active and storage.standby are mutually exclusive")
	}
	if !c.PostgreSQL() || !ident.MatchString(c.Database) || !ident.MatchString(c.User) || !hostname.MatchString(c.Host) || c.Port < 1 || c.Port > 65535 || c.Readers < 0 || c.Readers > 32 {
		return errors.New("invalid storage engine or PostgreSQL connection settings")
	}
	for _, path := range []string{c.RootCA, c.Certificate, c.Key} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\n\r'\\") {
			return errors.New("invalid PostgreSQL credential path")
		}
	}
	return nil
}

var ErrInUse = errors.New("PostgreSQL database already has an active Neptone writer")
var ErrFenced = errors.New("PostgreSQL writer lost ownership")
var connect = func(Config, bool, func()) (*sql.DB, error) {
	return nil, errors.New("PostgreSQL requires the postgres18 build with cgo, libpq and OpenSSL")
}

// Open returns separate pools. Each process pins one writer session, shared only in active/active mode.
// A lost writer never reconnects inside the process. Re-opening requires a
// complete startup, including migrations, grant reload and job recovery.
func Open(ctx context.Context, c Config, reader bool, onLoss func()) (*sql.DB, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.PostgreSQL() {
		return nil, errors.New("PostgreSQL storage not selected")
	}
	if f, e := os.Stat(c.Key); e != nil || !f.Mode().IsRegular() || (f.Mode().Perm() != 0600 && f.Mode().Perm() != 0400 && !(f.Mode().Perm() == 0440 && f.Sys().(*syscall.Stat_t).Uid == 0)) {
		return nil, errors.New("PostgreSQL key must be a private regular file (0600, 0400 or group-readable 0440 owned by root)")
	}
	db, err := connect(c, reader, onLoss)
	if err != nil {
		return nil, err
	}
	n := 1
	if reader {
		n = c.Readers
		if n == 0 {
			n = 4
		}
		db.SetConnMaxLifetime(15 * time.Minute)
		db.SetConnMaxIdleTime(2 * time.Minute)
	}
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("PostgreSQL startup: %w", err)
	}
	return db, nil
}
