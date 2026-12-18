package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Postgres support. MediaVault has one set of queries, written for SQLite and
// compiled by sqlc; on Postgres they run through the connector below, which
// changes only what the two dialects spell differently and cannot be
// written once:
//
//   - parameters: SQLite's ?, ?NNN and @name become $N (named arguments are
//     bound by name, as the SQLite driver does);
//   - json_each(x) over a JSON array of strings becomes the schema's
//     cm_json_each(x) (Postgres's own json_each reads objects);
//   - the type INTEGER becomes BIGINT (SQLite's INTEGER is 64 bits wide,
//     Postgres's 32) and BLOB becomes BYTEA, where they are types: after
//     AS in a CAST, and as a column's type in CREATE TABLE or ALTER TABLE
//     ADD; elsewhere (a column or alias named blob) the words stay. A
//     blob literal x'0A1B' becomes '\x0A1B'::bytea;
//   - a boolean in a result row is returned as the integer 0 or 1, and a
//     boolean argument is sent as one, because the schema keeps booleans as
//     integers in both databases;
//   - a string argument that is not valid UTF-8 or holds a NUL has those
//     bytes replaced (pgText).
//
// The other SQLite functions the queries use (instr, printf, group_concat,
// json_extract) exist in the Postgres schema under the same names, defined
// by its 0001 migration for exactly the uses MediaVault has. Search has no
// SQL: the in-memory indexes (shared/search) answer it on both databases.

// Dialect names the SQL database behind a *sql.DB.
type Dialect int

const (
	// SQLite is the default: one file in the data directory.
	SQLite Dialect = iota
	// Postgres is an external PostgreSQL server (18 or newer).
	Postgres
)

func (d Dialect) String() string {
	if d == Postgres {
		return "postgres"
	}
	return "sqlite"
}

// DialectOf reports which database d talks to.
func DialectOf(d *sql.DB) Dialect {
	if _, ok := d.Driver().(pgDriver); ok {
		return Postgres
	}
	return SQLite
}

// pgDriver is the driver of every Postgres handle opened here; its type is
// how DialectOf tells them apart. Open by name is not supported: handles
// come from a connector.
type pgDriver struct{}

func (pgDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("db: the postgres driver opens only through db.OpenPostgres")
}

type pgConnector struct {
	inner   driver.Connector
	onClose func() // test schemas are dropped when their handle closes
}

// Close is called by sql.DB.Close.
func (c pgConnector) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

func (c pgConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &pgConn{Conn: conn.(*stdlib.Conn)}, nil
}

func (pgConnector) Driver() driver.Driver { return pgDriver{} }

// newPGConnector parses a Postgres connection string (URL or key=value
// form) for the connector.
func newPGConnector(dsn string, opts ...PostgresOption) (driver.Connector, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// pgx quotes the connection string, password included, in some of
		// its parse errors: say only that it is malformed.
		return nil, errors.New("db: postgres connection string is malformed")
	}
	var o pgOptions
	for _, opt := range opts {
		opt(&o)
	}
	return connectorFor(cfg, o), nil
}

// connectorFor makes the connector for a parsed configuration.
func connectorFor(cfg *pgx.ConnConfig, o pgOptions) pgConnector {
	applyTLS(&cfg.Config, o)
	// A session idle inside a transaction for a minute is ended by the
	// server, so a caller stuck between two statements of a write (with
	// no deadline on its context) cannot hold the writer lock, and the
	// row locks it took, for ever. The connection string may say
	// otherwise. No statement_timeout: a context deadline bounds a
	// query, and a migration may rightly run long.
	if _, ok := cfg.RuntimeParams["idle_in_transaction_session_timeout"]; !ok {
		cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "60s"
	}
	return pgConnector{inner: stdlib.GetConnector(*cfg, stdlib.OptionShouldPing(shouldPing))}
}

// shouldPing decides whether the pool pings a connection before handing
// it out again: pgx's rule (idle for over a second), and also whenever the
// server has sent something unasked, which on an idle connection means
// it ended the session (a restart, a failover, an administrator). Without
// the second, a connection used within the second before a restart was
// handed out dead and the statement on it failed; with it the ping fails,
// database/sql drops the connection and takes another or a new one.
func shouldPing(_ context.Context, p stdlib.ShouldPingParams) bool {
	pc := p.Conn.PgConn()
	return p.IdleDuration > time.Second || pc.Frontend().ReadBufferLen() > 0 || sentUnasked(pc.Conn())
}

// pgConn is a pgx connection that rewrites each statement and its
// arguments on the way in and booleans on the way out.
type pgConn struct {
	*stdlib.Conn
}

func (c *pgConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *pgConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	q, plan, err := rewrite(query)
	if err != nil {
		return nil, err
	}
	st, err := c.Conn.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	return &pgStmt{inner: st.(*stdlib.Stmt), plan: plan}, nil
}

func (c *pgConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q, plan, err := rewrite(query)
	if err != nil {
		return nil, err
	}
	a, err := plan.bind(args)
	if err != nil {
		return nil, err
	}
	return c.Conn.ExecContext(ctx, q, a)
}

func (c *pgConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, plan, err := rewrite(query)
	if err != nil {
		return nil, err
	}
	a, err := plan.bind(args)
	if err != nil {
		return nil, err
	}
	rows, err := c.Conn.QueryContext(ctx, q, a)
	if err != nil {
		return nil, err
	}
	return pgRows{rows}, nil
}

type pgStmt struct {
	inner *stdlib.Stmt
	plan  bindPlan
}

func (s *pgStmt) Close() error  { return s.inner.Close() }
func (s *pgStmt) NumInput() int { return -1 }

func (s *pgStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *pgStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *pgStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	a, err := s.plan.bind(args)
	if err != nil {
		return nil, err
	}
	return s.inner.ExecContext(ctx, a)
}

func (s *pgStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	a, err := s.plan.bind(args)
	if err != nil {
		return nil, err
	}
	rows, err := s.inner.QueryContext(ctx, a)
	if err != nil {
		return nil, err
	}
	return pgRows{rows}, nil
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

// pgRows returns booleans as 0 or 1.
type pgRows struct{ driver.Rows }

func (r pgRows) Next(dest []driver.Value) error {
	if err := r.Rows.Next(dest); err != nil {
		return err
	}
	for i, v := range dest {
		if b, ok := v.(bool); ok {
			dest[i] = boolInt(b)
		}
	}
	return nil
}

// pgText makes s storable as Postgres text, which holds only valid UTF-8
// and never a NUL (SQLite's holds any bytes): each invalid sequence and NUL
// becomes U+FFFD. What MediaVault stores is valid UTF-8 without NUL already
// (file names that are not UTF-8 are skipped by the scan, names refuse
// control characters), so this changes only request values compared with
// stored ones, which then match nothing, as on SQLite.
func pgText(s string) string {
	if utf8.ValidString(s) && strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// bindPlan says which argument each $N of a rewritten statement takes:
// a name (from @name) or the position among the unnamed arguments.
type bindPlan []bindRef

type bindRef struct {
	name string // "" for a positional parameter
	pos  int    // 1-based, among the unnamed arguments
}

// bind orders args for the rewritten statement.
func (p bindPlan) bind(args []driver.NamedValue) ([]driver.NamedValue, error) {
	if len(p) == 0 {
		if len(args) > 0 {
			return nil, fmt.Errorf("db: statement has no parameters but %d arguments", len(args))
		}
		return nil, nil
	}
	var positional []driver.NamedValue
	named := map[string]driver.NamedValue{}
	for _, a := range args {
		if a.Name != "" {
			named[a.Name] = a
		} else {
			positional = append(positional, a)
		}
	}
	out := make([]driver.NamedValue, len(p))
	for i, r := range p {
		var a driver.NamedValue
		if r.name != "" {
			v, ok := named[r.name]
			if !ok {
				return nil, fmt.Errorf("db: missing named argument @%s", r.name)
			}
			a = v
		} else {
			if r.pos > len(positional) {
				return nil, fmt.Errorf("db: missing argument %d", r.pos)
			}
			a = positional[r.pos-1]
		}
		v := a.Value
		// A pointer is its value or NULL, as database/sql binds it for
		// SQLite; pgx would take a *bool as it is and refuse it.
		if rv := reflect.ValueOf(v); rv.IsValid() && rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				v = nil
			} else if e := rv.Elem(); e.Kind() == reflect.Bool || e.Kind() == reflect.String {
				v = e.Interface()
			}
		}
		switch x := v.(type) {
		case bool:
			v = boolInt(x)
		case string:
			v = pgText(x)
		}
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out, nil
}

// rewritten caches rewrite's results by query text: the queries are a
// fixed set (sqlc's, plus fixed fragments put together), and every
// statement is otherwise re-read on every Prepare, Exec and Query. It is
// bounded: when full it starts again, and a statement longer than
// rewriteCacheText (a migration) is not kept.
var rewritten struct {
	sync.RWMutex
	m map[string]rewriteResult
}

type rewriteResult struct {
	query string
	plan  bindPlan
}

const (
	rewriteCacheSize = 4096
	rewriteCacheText = 16 << 10
)

// rewrite is rewriteText through the cache. The plan it returns is shared:
// callers only read it.
func rewrite(query string) (string, bindPlan, error) {
	rewritten.RLock()
	r, ok := rewritten.m[query]
	rewritten.RUnlock()
	if ok {
		return r.query, r.plan, nil
	}
	q, plan, err := rewriteText(query)
	if err != nil || len(query) > rewriteCacheText {
		return q, plan, err
	}
	rewritten.Lock()
	if rewritten.m == nil || len(rewritten.m) >= rewriteCacheSize {
		rewritten.m = make(map[string]rewriteResult)
	}
	rewritten.m[query] = rewriteResult{q, plan}
	rewritten.Unlock()
	return q, plan, nil
}

// rewriteText turns a statement written for SQLite into Postgres's
// spelling (see the package comment above). It reads the text as tokens:
// nothing inside a string, a quoted identifier, a dollar-quoted body or a
// comment is changed.
//
// Parameters are numbered as SQLite numbers them: ?NNN is NNN; a plain ?
// or a new @name is one more than the largest number so far; a repeated
// @name keeps its number.
//
// INTEGER and BLOB are types only after AS in a CAST, and after a column's
// name in a CREATE TABLE's column list (first in an element) or in an
// ALTER TABLE's ADD [COLUMN]; to tell, it keeps the open parentheses, the
// statement's first word and the last two tokens.
func rewriteText(query string) (string, bindPlan, error) {
	var (
		b       strings.Builder
		refs    = map[int]bindRef{}
		names   = map[string]int{}
		largest int
		posNext = 1 // next positional argument for a plain ?

		parens       []byte // per open parenthesis: castParen, columnsParen or 0
		first        string // the statement's first word, upper case
		createTable  bool   // in CREATE TABLE before its column list
		last, before string // the last two tokens: words in upper case, `"` for a quoted name
	)
	tok := func(t string) { before, last = last, t }
	isName := func(t string) bool { return t == `"` || (t != "" && isIdentStart(t[0])) }
	b.Grow(len(query) + 16)
	n := len(query)
	for i := 0; i < n; {
		ch := query[i]
		switch {
		case ch == '\'' || ch == '"':
			j := skipQuoted(query, i, ch)
			b.WriteString(query[i:j])
			i = j
			tok(string(ch))
		case ch == '-' && i+1 < n && query[i+1] == '-':
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				j = n - i
			}
			b.WriteString(query[i : i+j])
			i += j
		case ch == '/' && i+1 < n && query[i+1] == '*':
			j := strings.Index(query[i+2:], "*/")
			end := n
			if j >= 0 {
				end = i + 2 + j + 2
			}
			b.WriteString(query[i:end])
			i = end
		case ch == '$' && (i == 0 || !isIdent(query[i-1])):
			// A dollar-quoted body ($$...$$ or $tag$...$tag$) is copied as it
			// is; $N is already Postgres's.
			j := i + 1
			for j < n && isIdent(query[j]) && !(query[j] >= '0' && query[j] <= '9' && j == i+1) {
				j++
			}
			if j < n && query[j] == '$' {
				tag := query[i : j+1]
				end := strings.Index(query[j+1:], tag)
				if end < 0 {
					b.WriteString(query[i:])
					i = n
				} else {
					stop := j + 1 + end + len(tag)
					b.WriteString(query[i:stop])
					i = stop
				}
				tok("$")
				continue
			}
			b.WriteByte(ch)
			i++
			tok("$")
		case ch == '?':
			j := i + 1
			for j < n && query[j] >= '0' && query[j] <= '9' {
				j++
			}
			num := largest + 1
			if j > i+1 {
				v, err := strconv.Atoi(query[i+1 : j])
				if err != nil || v < 1 {
					return "", nil, fmt.Errorf("db: bad parameter %q", query[i:j])
				}
				num = v
				refs[num] = bindRef{pos: num}
				posNext = max(posNext, num+1)
			} else {
				// After a ?NNN a plain ? takes the next number and that
				// argument, as in SQLite ("a=?1 AND b IN (?,?)" reads
				// arguments 1, 2 and 3). Among @names it is the next
				// unnamed argument.
				pos := posNext
				if len(names) == 0 {
					pos = max(pos, num)
				}
				refs[num] = bindRef{pos: pos}
				posNext = pos + 1
			}
			largest = max(largest, num)
			b.WriteString("$" + strconv.Itoa(num))
			i = j
			tok("?")
		case ch == '@' && i+1 < n && isIdentStart(query[i+1]):
			j := i + 1
			for j < n && isIdent(query[j]) {
				j++
			}
			name := query[i+1 : j]
			num, ok := names[name]
			if !ok {
				largest++
				num = largest
				names[name] = num
				refs[num] = bindRef{name: name}
			}
			b.WriteString("$" + strconv.Itoa(num))
			i = j
			tok("?")
		case (ch == 'x' || ch == 'X') && i+1 < n && query[i+1] == '\'' && (i == 0 || !isIdent(query[i-1])):
			// A blob literal, x'0A1B': SQLite's spelling of what Postgres
			// writes '\x0A1B'::bytea (its x'..' is a bit string).
			end := strings.IndexByte(query[i+2:], '\'')
			if end < 0 {
				return "", nil, fmt.Errorf("db: unterminated blob literal")
			}
			hex := query[i+2 : i+2+end]
			for k := 0; k < len(hex); k++ {
				if !strings.ContainsRune("0123456789abcdefABCDEF", rune(hex[k])) {
					return "", nil, fmt.Errorf("db: bad blob literal")
				}
			}
			b.WriteString(`'\x` + hex + `'::bytea`)
			i += 2 + end + 1
			tok("'")
		case isIdentStart(ch) && (i == 0 || !isIdent(query[i-1])):
			j := i
			for j < n && isIdent(query[j]) {
				j++
			}
			word := query[i:j]
			upper := strings.ToUpper(word)
			top := byte(0)
			if len(parens) > 0 {
				top = parens[len(parens)-1]
			}
			isType := (top == castParen && last == "AS") ||
				(top == columnsParen && isName(last) && (before == "(" || before == ",")) ||
				(first == "ALTER" && len(parens) == 0 && isName(last) && (before == "COLUMN" || (before == "ADD" && last != "COLUMN")))
			switch {
			case upper == "JSON_EACH" && j < n && query[j] == '(':
				word = "cm_json_each"
			case upper == "INTEGER" && isType:
				word = "BIGINT"
			case upper == "BLOB" && isType:
				word = "BYTEA"
			}
			switch {
			case first == "":
				first = upper
			case upper == "TABLE" && first == "CREATE" && len(parens) == 0:
				createTable = true
			case upper == "AS" && len(parens) == 0:
				createTable = false // CREATE TABLE ... AS SELECT has no column list
			}
			b.WriteString(word)
			i = j
			tok(upper)
		default:
			b.WriteByte(ch)
			i++
			switch ch {
			case ' ', '\t', '\n', '\r', '\f':
				continue
			case '(':
				kind := byte(0)
				if last == "CAST" {
					kind = castParen
				} else if createTable && len(parens) == 0 {
					kind, createTable = columnsParen, false
				}
				parens = append(parens, kind)
			case ')':
				if len(parens) > 0 {
					parens = parens[:len(parens)-1]
				}
			case ';':
				parens, first, createTable = parens[:0], "", false
			}
			tok(string(ch))
		}
	}
	plan := make(bindPlan, largest)
	for k := 1; k <= largest; k++ {
		r, ok := refs[k]
		if !ok {
			return "", nil, fmt.Errorf("db: parameter $%d is never used", k)
		}
		plan[k-1] = r
	}
	return b.String(), plan, nil
}

// Kinds of open parenthesis rewriteText tells apart.
const (
	castParen    byte = 'c' // CAST(
	columnsParen byte = 't' // a CREATE TABLE's column list
)

// skipQuoted returns the index just past the quoted run starting at i
// (a doubled quote stays inside it).
func skipQuoted(s string, i int, q byte) int {
	for j := i + 1; j < len(s); j++ {
		if s[j] == q {
			if j+1 < len(s) && s[j+1] == q {
				j++
				continue
			}
			return j + 1
		}
	}
	return len(s)
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdent(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }
