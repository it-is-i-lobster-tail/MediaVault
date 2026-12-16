package core

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
)

func TestNamedConsoleAudit(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	const uri = "urn:neptone:console:test"
	const tag = "1234567812345678"
	r.Header.Set(ConsoleOperatorHeader, "alice")
	if name, err := consoleOperator(r, "urn:neptone:operator:test", tag); err != nil || name != "" {
		t.Fatal("honored untrusted operator")
	}
	if _, err := consoleOperator(r, uri, ""); err == nil {
		t.Fatal("missing session accepted")
	}
	name, err := consoleOperator(r, uri, tag)
	if err != nil || name != "alice" {
		t.Fatal("console operator missing")
	}
	r.Header.Add(ConsoleOperatorHeader, "bob")
	if _, err := consoleOperator(r, uri, tag); err == nil {
		t.Fatal("duplicate accepted")
	}
	r.Header.Set(ConsoleOperatorHeader, "admin:spoof")
	if _, err := consoleOperator(r, uri, tag); err == nil {
		t.Fatal("invalid name accepted")
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("CREATE TABLE audit(id,actor,operation,target,created,session)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(WithConsoleSession(t.Context(), tag), consoleOperatorKey{}, name)
	if err = Audit(ctx, tx, "id", "admin", "op", "target"); err != nil {
		t.Fatal(err)
	}
	var actor, session string
	if err = tx.QueryRow("SELECT actor,session FROM audit").Scan(&actor, &session); err != nil || actor != "admin:alice" || session != tag {
		t.Fatalf("audit row %q %q %v", actor, session, err)
	}
}
