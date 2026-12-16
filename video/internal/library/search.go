package library

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// The search statements are hand-written because sqlc cannot parse a MATCH
// against the FTS5 table itself. Their text is constant; the query string
// is bound. Visibility is part of each WHERE, so LIMIT counts only rows the
// caller may see.
const (
	searchItemsSQL = `SELECT ref_id FROM search_index
WHERE search_index MATCH @q
  AND ref_kind <> 'person'
  AND (@lib = '' OR library_id = @lib)
  AND (@all = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = @uid AND a.library_id = search_index.library_id))
ORDER BY rank
LIMIT @lim`
	searchPeopleSQL = `SELECT ref_id FROM search_index
WHERE search_index MATCH @q
  AND ref_kind = 'person'
  AND EXISTS (SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id
      WHERE ip.person_id = search_index.ref_id
        AND (@lib = '' OR i.library_id = @lib)
        AND (@all = 1
          OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = @uid AND a.library_id = i.library_id)))
ORDER BY rank
LIMIT @lim`
)

// The same statements on Postgres, where search_index is a table whose
// terms column holds the row's words (db.SearchTerms) weighted by column:
// title and original title A, people B, overview D. Ranking divides by the
// row's length (normalisation 1), so, as with FTS5's bm25, a word in a
// short title outranks the same word in a long overview.
const (
	pgSearchItemsSQL = `SELECT ref_id FROM search_index
WHERE terms @@ CAST(@q AS tsquery)
  AND ref_kind <> 'person'
  AND (@lib = '' OR library_id = @lib)
  AND (@all = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = @uid AND a.library_id = search_index.library_id))
ORDER BY ts_rank(terms, CAST(@q AS tsquery), 1) DESC, rowid
LIMIT @lim`
	pgSearchPeopleSQL = `SELECT ref_id FROM search_index
WHERE terms @@ CAST(@q AS tsquery)
  AND ref_kind = 'person'
  AND EXISTS (SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id
      WHERE ip.person_id = search_index.ref_id
        AND (@lib = '' OR i.library_id = @lib)
        AND (@all = 1
          OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = @uid AND a.library_id = i.library_id)))
ORDER BY ts_rank(terms, CAST(@q AS tsquery), 1) DESC, rowid
LIMIT @lim`
)

const (
	maxSearchTokens = 8
	maxTokenRunes   = 64
)

// queryWords splits free text into the words of a search: letters and
// digits (db.SplitSearchWords), at most maxSearchTokens of them (later ones
// are ignored), each cut to maxTokenRunes.
func queryWords(text string) []string {
	words := db.SplitSearchWords(text)
	if len(words) > maxSearchTokens {
		words = words[:maxSearchTokens]
	}
	for i, w := range words {
		if r := []rune(w); len(r) > maxTokenRunes {
			words[i] = string(r[:maxTokenRunes])
		}
	}
	return words
}

// ftsQuery turns free text into a safe FTS5 query: the words of queryWords
// become quoted phrases ANDed together, the last one a prefix. Decomposed
// input ("e" + U+0301, as macOS and iOS produce) stays one word and matches
// through the index's remove_diacritics. Nothing the user typed is passed
// through as FTS syntax. Returns "" when no word remains.
func ftsQuery(text string) string {
	words := queryWords(text)
	parts := make([]string, 0, len(words))
	for _, w := range words {
		// Only letters and digits remain, so no quote can appear inside.
		parts = append(parts, `"`+w+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	parts[len(parts)-1] += "*"
	return strings.Join(parts, " ")
}

// pgQuery is ftsQuery for Postgres: a tsquery of the words normalised as
// the index's terms are (db.SearchWord), quoted, ANDed, the last a prefix.
func pgQuery(text string) string {
	words := queryWords(text)
	parts := make([]string, 0, len(words))
	for _, w := range words {
		// Letters and digits only: no quote or backslash inside.
		parts = append(parts, "'"+db.SearchWord(w)+"'")
	}
	if len(parts) == 0 {
		return ""
	}
	parts[len(parts)-1] += ":*"
	return strings.Join(parts, " & ")
}

// Search finds visible items and people matching q, best first. libraryID
// ("" for all) narrows both: people to those credited in that library.
// limit applies to items and people separately (default 20, max 50). Words
// match as prefixes; the tokenizer has no CJK word segmentation, so a run of
// CJK characters is one word and only its prefixes match, not a substring
// in the middle of it.
func (s *Store) Search(ctx context.Context, a Access, q, libraryID string, limit int) (SearchResult, error) {
	res := SearchResult{Items: []ItemSummary{}, People: []Person{}}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 50)
	match, itemsSQL, peopleSQL := ftsQuery(q), searchItemsSQL, searchPeopleSQL
	if s.pg {
		match, itemsSQL, peopleSQL = pgQuery(q), pgSearchItemsSQL, pgSearchPeopleSQL
	}
	if match == "" {
		return res, nil
	}
	args := []any{sql.Named("q", match), sql.Named("lib", libraryID), sql.Named("all", a.allInt()),
		sql.Named("uid", a.UserID), sql.Named("lim", limit)}
	itemIDs, err := s.searchIDs(ctx, itemsSQL, args)
	if err != nil {
		return res, err
	}
	personIDs, err := s.searchIDs(ctx, peopleSQL, args)
	if err != nil {
		return res, err
	}
	if res.Items, err = s.loadSummaries(ctx, a, itemIDs); err != nil {
		return res, err
	}
	if res.People, err = s.loadPeople(ctx, a, libraryID, personIDs); err != nil {
		return res, err
	}
	return res, nil
}

func (s *Store) searchIDs(ctx context.Context, query string, args []any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("library: search: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("library: search: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: search: %w", err)
	}
	return ids, nil
}
