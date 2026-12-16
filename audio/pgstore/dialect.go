package pgstore

import (
	"database/sql/driver"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// Only application-authored SQL enters this adapter. Values are never
// interpolated. Expand repeated numeric SQLite parameters because libpq
// infers a type independently for each occurrence.
var parameter = regexp.MustCompile(`'(?:''|[^'])*'|\?[0-9]*`)
var nocase = regexp.MustCompile(`(?i)([a-z_.]+) collate nocase`)
var translate = strings.NewReplacer(
	" INDEXED BY audit_by_time", "",
	"? IS NULL", "?::text IS NULL",
	"sqlite_sequence", "sequence_heads",
	"instr(", "strpos(",
	"char(0)", "chr(31)", "char(31)", "chr(31)",
	"coalesce(t.available,0) AND", "coalesce(t.available,0)<>0 AND",
	"max(coalesce(s.not_after,9223372036854775807),coalesce(s.next_not_after,0))", "greatest(coalesce(s.not_after,9223372036854775807),coalesce(s.next_not_after,0))",
	"book_search MATCH ?", "document @@ prefix_query(?)",
	"podcast_search MATCH ?", "document @@ prefix_query(?)",
	"music_search MATCH ?", "kind=split_part(?, '\"',2) AND document @@ prefix_query(substring(?1 from ' AND [{]name extra[}]:(.*)$'))",
	"COALESCE(?,x'')", "COALESCE(?,''::bytea)",
	",x'',?", ",''::bytea,?",
	"SELECT count(*) FROM sqlite_master WHERE type='table' AND name=", "SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname='neptone' AND tablename=",
)

func bind(q string, args []driver.NamedValue) (string, []driver.NamedValue, error) {
	if strings.HasPrefix(q, "-- PostgreSQL 18 baseline.") {
		return q, args, nil
	}
	q = translate.Replace(q)
	if strings.Contains(q, "COLLATE NOCASE") {
		q = nocase.ReplaceAllString(q, "lower($1)")
	}
	if strings.HasPrefix(q, "INSERT OR IGNORE INTO ") {
		q = strings.Replace(q, "INSERT OR IGNORE INTO", "INSERT INTO", 1) + " ON CONFLICT DO NOTHING"
	}
	if strings.HasPrefix(q, "INSERT INTO music_search(") {
		q += " RETURNING rowid"
	}
	var out []driver.NamedValue
	var missing bool
	last := 0
	q = parameter.ReplaceAllStringFunc(q, func(token string) string {
		if token[0] != '?' {
			return token
		}
		idx := last + 1
		if len(token) > 1 {
			idx, _ = strconv.Atoi(token[1:])
		}
		if idx < 1 || idx > len(args) {
			missing = true
			return token
		}
		if idx > last {
			last = idx
		}
		out = append(out, args[idx-1])
		return "$" + strconv.Itoa(len(out))
	})
	if missing {
		return "", nil, errors.New("invalid SQL parameter index")
	}
	return q, out, nil
}
