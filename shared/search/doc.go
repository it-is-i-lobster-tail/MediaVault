// Package search is the in-memory search engine the products share: one
// Index per product (video, music, audiobooks, podcasts), each with its own
// schema of weighted text fields, all in one process. It holds no database
// and serves no HTTP; a feeder (package shared/search/feed) loads it and
// keeps it current, handlers search it.
//
// # Matching and ranking
//
// Text is cut into words of letters and digits, lower-cased and stripped
// of the diacritics of Latin letters (Terms), the same way for documents
// and queries whatever the database. A query keeps at most
// MaxQueryWords words of at most MaxWordRunes runes. Every word must match
// the document in some field: as the same term, as a prefix of a term (the
// last word only), or, for words of five runes or more, as a term one
// insertion, deletion, substitution or adjacent swap away. Each word adds
// the best of its matches: the field's weight times 1.0, 0.8 or 0.5 for
// the kind of match, times a length factor that favours short fields a
// little (1.0 for a one-word field, down to 0.9). The sum is divided by
// the word count times the heaviest weight, so scores lie in (0, 1] and
// compare across indexes. Equal scores order by Document.Tie (higher
// first), then kind, then id. Text is not split into CJK words.
//
// # Design
//
// An index is an immutable base segment plus a small delta, published
// together behind an atomic pointer, so a search never takes a lock. The
// base keeps every term in one sorted byte arena (a prefix is a run of
// terms), posting lists in one []uint32 with a byte per posting bounding
// its score, a forward index of term-and-field entries per document, and
// a deletion-neighbourhood table of hashed one-rune deletions for typo
// lookups: a handful of binary searches per word instead of a scan of the
// vocabulary. None of these hold pointers, so the garbage collector has
// little to trace. A search reads the postings of its most selective word,
// skips postings whose bound cannot reach the current top hits, and scores
// the rest from the forward index.
//
// Upsert appends to the delta and Delete marks the old version dead with
// the change number, which views published earlier ignore; the delta is
// scanned linearly. After defaultMergeAt changes a background goroutine
// folds it into a new base in linear passes, and changes go on meanwhile.
// Load builds a new base aside and swaps it in. Close stops the merge.
// Writers (Load, Upsert, Delete) are serialised by a mutex, so a feeder
// calls them from one goroutine and handlers search from any number.
//
// # Measured
//
// BenchmarkSearch2M and BenchmarkMerge2M (go test -run '^$' -bench 2M
// -benchtime 2000x -cpu 1, GOMAXPROCS=1, Intel Xeon 2.30GHz, Go 1.27.5):
// 2,000,000 documents of three fields and six words on average, words
// drawn Zipf-like (s = 1.05) from 1,500,000 random words, 892,347 of which
// occur; UUID-shaped ids; queries taken from documents, so common words
// are asked for as often as they occur.
//
//	load (build)                 11.3 s
//	bytes held (Stats.Bytes)     329 MB (live heap growth 332 MB)
//	1-word prefix (3 letters)    p50 181 µs, p99 16.9 ms, mean 2.9 ms
//	3-word query                 p50  64 µs, p99 11.1 ms, mean 0.73 ms
//	1-word typo (swap)           p50 152 µs, p99  8.2 ms, mean 1.2 ms
//	merge of a full delta        0.65 s, in the background
//
// Known limits, kept as they are: the slow tail is queries made only of
// the most common words, whose postings run to hundreds of thousands
// (above, a one-word prefix's p99 is 17 ms against a mean of 2.9 ms); at
// the sizes the products reach (TestSearchScale in core/cmd/mediavault,
// 417k music documents) the index's own answer to a three-letter prefix
// stays under 4 ms at p95 and loading the hits from the database is most
// of a request. The delta is merged after a fixed defaultMergeAt (4096)
// changes, so a large import merges once per 4096 changes, each merge
// linear in the base, in the background. A merge or a load briefly holds
// a second base.
package search
