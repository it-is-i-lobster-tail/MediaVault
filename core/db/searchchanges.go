package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// RecordSearchChange records, inside the caller's write transaction, that
// the document (kind, id) of the in-memory search index named index has
// changed: added, edited or removed alike, since the index's feeder reads
// the document's current state and treats its absence as a deletion. The
// row commits or rolls back with the data, so a change is never lost and
// never seen before its data.
//
// tx is the transaction a Tx callback is given (video's Writer and the
// audio side's App.Write both hold it). After that transaction commits,
// every channel from WatchSearchChanges on the same database receives a
// signal; a transaction begun some other way still records the row, which
// the feeders then find at their next poll.
func RecordSearchChange(ctx context.Context, tx *sql.Tx, index, kind, id string) error {
	if index == "" || kind == "" || id == "" {
		return errors.New("db: search change without index, kind or id")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_changes(index_name, kind, ref_id, at) VALUES (?, ?, ?, ?)`,
		index, kind, id, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("db: record search change %s %s/%s: %w", index, kind, id, err)
	}
	if v, ok := txStates.Load(tx); ok {
		v.(*txState).searchChanged.Store(true)
	}
	return nil
}

// WatchSearchChanges returns a channel that receives a value after each
// commit of a Tx on d that called RecordSearchChange, and a function that
// stops the watch. The channel holds one pending signal, so a burst of
// commits wakes a slow reader once and a writer never waits for it.
func WatchSearchChanges(d *sql.DB) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	w := watchersOf(d)
	w.mu.Lock()
	w.chans[ch] = struct{}{}
	w.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.mu.Lock()
			delete(w.chans, ch)
			w.mu.Unlock()
		})
	}
}

// txState is what runGated knows of a transaction it runs, so a helper
// given only the *sql.Tx can mark it.
type txState struct {
	d             *sql.DB
	searchChanged atomic.Bool
}

type searchWatchers struct {
	mu    sync.Mutex
	chans map[chan struct{}]struct{}
}

var (
	txStates      sync.Map // *sql.Tx -> *txState, while runGated runs it
	searchWatches sync.Map // *sql.DB -> *searchWatchers
)

func watchersOf(d *sql.DB) *searchWatchers {
	w, _ := searchWatches.LoadOrStore(d, &searchWatchers{chans: map[chan struct{}]struct{}{}})
	return w.(*searchWatchers)
}

func beginTxState(d *sql.DB, tx *sql.Tx) *txState {
	st := &txState{d: d}
	txStates.Store(tx, st)
	return st
}

func endTxState(tx *sql.Tx) { txStates.Delete(tx) }

// committed wakes the database's search watchers if the transaction
// recorded a search change. Never blocks: a full channel already has a
// wake-up pending.
func (st *txState) committed() {
	if !st.searchChanged.Load() {
		return
	}
	v, ok := searchWatches.Load(st.d)
	if !ok {
		return
	}
	w := v.(*searchWatchers)
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.chans {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
