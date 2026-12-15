package pgstore

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validConfig() Config {
	return Config{Engine: "postgresql", Host: "db.internal", Port: 5432, Database: "neptone", User: "service", RootCA: "/ca.pem", Certificate: "/client.pem", Key: "/client.key"}
}
func TestEngineChoice(t *testing.T) {
	cluster := validConfig()
	cluster.ActiveActive = true
	for _, c := range []Config{{}, {Engine: "sqlite"}, validConfig(), cluster} {
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{`null`, `{}`, `{"engine":"sqlite","host":"db"}`, `{"engine":"sqlite","standby":true}`, `{"engine":"sqlite","active_active":true}`, `{"engine":"postgresql"}`, `{"engine":"sqlite","tls":false}`} {
		var c Config
		if err := json.Unmarshal([]byte(raw), &c); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, edit := range []func(*Config){
		func(c *Config) { c.ActiveActive, c.Standby = true, true },
		func(c *Config) { c.Engine = "postgres" },
		func(c *Config) { c.Host = "db,backup" },
		func(c *Config) { c.Port = 0 },
		func(c *Config) { c.Database = "db name" },
		func(c *Config) { c.User = "operator'" },
		func(c *Config) { c.RootCA = "relative.pem" },
		func(c *Config) { c.Key = "/keys/../client.key" },
		func(c *Config) { c.Certificate = "/cert\x00" },
		func(c *Config) { c.Readers = 33 },
	} {
		c := validConfig()
		edit(&c)
		if c.Validate() == nil {
			t.Errorf("accepted invalid configuration %+v", c)
		}
	}
	c := validConfig()
	c.Key = filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(c.Key, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.Key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), c, true, nil); err == nil || !strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("insecure key permission: %v", err)
	}
}

func TestBind(t *testing.T) {
	vals := []driver.NamedValue{{Ordinal: 1, Value: "a?'é"}, {Ordinal: 2, Value: int64(4)}, {Ordinal: 3, Value: "?"}}
	got, args, err := bind("SELECT ?2,?1,'?','can''t ?1',?2,?", vals)
	if err != nil || got != "SELECT $1,$2,'?','can''t ?1',$3,$4" || len(args) != 4 || args[0] != vals[1] || args[1] != vals[0] || args[2] != vals[1] || args[3] != vals[2] {
		t.Fatalf("%s %v %v", got, args, err)
	}
	for _, q := range []string{"SELECT ?0", "SELECT ?4", "SELECT ?,?,?,?"} {
		if _, _, err := bind(q, vals); err == nil {
			t.Errorf("accepted %s", q)
		}
	}
}
