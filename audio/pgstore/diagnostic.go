//go:build postgres_diagnostics && postgres18 && cgo

package pgstore

import "fmt"

func init() {
	debugStatement = func(q, e string) { fmt.Printf("PG-DIAG %s %s\n", e, q[:min(250, len(q))]) }
}
