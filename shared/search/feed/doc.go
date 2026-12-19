// Package feed keeps an in-memory search.Index equal to the database: it
// builds the index at start-up from the product's documents and then
// applies every committed change, read from the search_changes table.
//
// # Usage
//
// A product records each change of a searchable document in the write
// transaction that makes it (video's Writer and the audio side's
// App.Write both hold the *sql.Tx):
//
//	err := db.Tx(ctx, d, func(tx *sql.Tx) error {
//		// ... write the track ...
//		return db.RecordSearchChange(ctx, tx, "music", "track", id)
//	})
//
// A deletion is recorded the same way. At start-up it starts one feeder
// per index and closes it (then the index) at shutdown:
//
//	f, err := feed.Start(ix, d, feed.Source{
//		All:  func(ctx context.Context) iter.Seq2[search.Document, error] { ... },
//		Load: func(ctx context.Context, tx *sql.Tx, keys []feed.Key) ([]search.Document, error) { ... },
//	}, feed.Options{})
//	defer f.Close()
//
// A search handler first calls f.Check(), which is ErrPreparing until the
// first build has finished (a 503 "preparing" with Retry-After), then
// searches ix. Status feeds an admin page; Rebuild rebuilds on demand
// while the old content keeps answering; CatchUp is for tests.
//
// # How changes arrive
//
// The commit of a db.Tx that recorded a change wakes every feeder on that
// database at once (db.WatchSearchChanges, a non-blocking signal); a poll
// every Options.Poll finds changes other processes wrote. A pass reads
// the rows after its position in seq order, of every index (so a missing
// number is a real gap, not another index's row), keeps its own index's
// keys, loads each key once through Source.Load (in a read transaction,
// db.ReadTx), upserts what comes back and deletes the rest. Position
// moves only after a page is applied, so a failed pass is repeated;
// errors are logged and retried with backoff.
//
// # Builds and the change race
//
// A build reads the newest seq S, then streams Source.All into
// Index.Load, then applies every row after S. All need not be a snapshot:
// a change committed during the load has a seq above S and is applied
// after it whether or not All saw it, and applying a change reloads the
// document's current state, so applying one twice is harmless. Writes
// never wait for a build: no transaction is held across it.
//
// # Sequence gaps
//
// On SQLite there is one writer and seq is handed out under it, so rows
// commit in seq order. On Postgres an identity number is taken at insert
// and the row is visible only at commit, so a lower seq could commit after
// a higher one. Every db.Tx holds the writers' advisory lock from begin to
// commit, which already orders them; the feeder does not rely on it, so a
// writer outside db.Tx (a raw transaction, another tool) is covered too.
// Every number skipped while reading is a gap, remembered for
// Options.GapWait (a minute; write transactions are short) and asked for
// again on each pass until it appears (and is applied) or expires (a
// rollback). A build seeds the gaps at or below S: the missing numbers
// above the newest row older than GapWait. At most 4096 gaps are kept.
//
// # Pruning
//
// Rows older than Options.PruneAge (24 h) are deleted, at most
// PruneBatch per pass, in a short write transaction, and never at or
// after the position of any feeder on the same database in this process.
// A feeder elsewhere (a second server) may still lag behind a prune, so a
// pass rebuilds instead when the row at its position has gone (prunes go
// oldest first, so later unread rows may have gone with it), when the
// numbering went back below its position (a restored database), or when
// its last successful pass is older than half of PruneAge.
package feed
