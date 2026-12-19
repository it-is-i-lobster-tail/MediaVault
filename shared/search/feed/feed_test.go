package feed

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"log/slog"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

const testIndex = "test"

// store is the product side of a test: documents in a table of the test
// database, changed in the same transaction as their change rows.
type store struct {
	t *testing.T
	d *sql.DB

	mu        sync.Mutex
	loads     [][]Key
	views     []int64 // the newest seq each load call under watchViews saw
	duringAll func()  // run once, after All's first document
}

func newStore(t *testing.T) *store {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE feedtest_docs(kind TEXT NOT NULL, id TEXT NOT NULL, title TEXT NOT NULL, PRIMARY KEY(kind, id))`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &store{t: t, d: d}
}

func (s *store) source() Source {
	return Source{All: s.all, Load: s.load}
}

func (s *store) all(ctx context.Context) iter.Seq2[search.Document, error] {
	return func(yield func(search.Document, error) bool) {
		docs, err := s.query(ctx, `SELECT kind, id, title FROM feedtest_docs ORDER BY kind, id`)
		if err != nil {
			yield(search.Document{}, err)
			return
		}
		for i, d := range docs {
			if !yield(d, nil) {
				return
			}
			if i == 0 {
				s.mu.Lock()
				hook := s.duringAll
				s.duringAll = nil
				s.mu.Unlock()
				if hook != nil {
					hook()
				}
			}
		}
	}
}

func (s *store) load(ctx context.Context, tx *sql.Tx, keys []Key) ([]search.Document, error) {
	// The newest seq as this call reads the database: every call of one
	// Feeder.Load must see the same one.
	var top sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(seq) FROM search_changes`).Scan(&top); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.loads = append(s.loads, slices.Clone(keys))
	if ctx.Value(watchViews{}) != nil {
		s.views = append(s.views, top.Int64)
	}
	s.mu.Unlock()
	q := `SELECT kind, id, title FROM feedtest_docs WHERE ` + strings.TrimSuffix(strings.Repeat(`(kind = ? AND id = ?) OR `, len(keys)), ` OR `)
	var args []any
	for _, k := range keys {
		args = append(args, k.Kind, k.ID)
	}
	return queryOn(ctx, tx, q, args...)
}

// watchViews marks a context whose load calls record the state they read,
// apart from the feeder's own.
type watchViews struct{}

func (s *store) query(ctx context.Context, q string, args ...any) ([]search.Document, error) {
	return queryOn(ctx, s.d, q, args...)
}

func queryOn(ctx context.Context, on interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, q string, args ...any) ([]search.Document, error) {
	rows, err := on.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []search.Document
	for rows.Next() {
		var d search.Document
		var title string
		if err := rows.Scan(&d.Kind, &d.ID, &title); err != nil {
			return nil, err
		}
		d.Fields = []string{title}
		out = append(out, d)
	}
	return out, rows.Err()
}

// put writes a document and its change in one transaction.
func (s *store) put(id, title string) {
	s.t.Helper()
	ctx := context.Background()
	if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', ?, ?) ON CONFLICT(kind, id) DO UPDATE SET title = excluded.title`, id, title); err != nil {
			return err
		}
		return db.RecordSearchChange(ctx, tx, testIndex, "doc", id)
	}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store) del(id string) {
	s.t.Helper()
	ctx := context.Background()
	if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM feedtest_docs WHERE kind = 'doc' AND id = ?`, id); err != nil {
			return err
		}
		return db.RecordSearchChange(ctx, tx, testIndex, "doc", id)
	}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store) exec(q string, args ...any) {
	s.t.Helper()
	ctx := context.Background()
	if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}); err != nil {
		s.t.Fatalf("%s: %v", q, err)
	}
}

func (s *store) maxSeq() int64 {
	s.t.Helper()
	var n sql.NullInt64
	if err := s.d.QueryRow(`SELECT max(seq) FROM search_changes`).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n.Int64
}

func newIndex(t *testing.T) *search.Index {
	t.Helper()
	ix, err := search.New(search.Schema{Name: testIndex, Fields: []search.Field{{Name: "title", Weight: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return ix
}

func start(t *testing.T, s *store, ix *search.Index, opt Options) *Feeder {
	t.Helper()
	if opt.Poll == 0 {
		opt.Poll = time.Hour // CatchUp and wake-ups drive the tests
	}
	f, err := Start(ix, s.d, s.source(), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func catchUp(t *testing.T, f *Feeder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := f.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
}

// ids returns the ids found for q, sorted.
func ids(ix *search.Index, q string) []string {
	var out []string
	for _, h := range ix.Search(search.Query{Text: q, Scopes: search.Scopes{All: true}, Limit: search.MaxLimit}) {
		out = append(out, h.ID)
	}
	slices.Sort(out)
	return out
}

func wantIDs(t *testing.T, ix *search.Index, q string, want ...string) {
	t.Helper()
	if got := ids(ix, q); !slices.Equal(got, want) {
		t.Errorf("search %q: %v, want %v", q, got, want)
	}
}

func TestStartWithExistingRows(t *testing.T) {
	s := newStore(t)
	for i := range 50 {
		s.put(string(rune('a'+i%26))+string(rune('a'+i/26)), "common")
	}
	s.put("x1", "zebra")
	// Another index's change is not this index's business.
	s.exec(`INSERT INTO search_changes(index_name, kind, ref_id, at) VALUES ('other', 'doc', 'x1', 0)`)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	if err := f.WaitReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	if n := ix.Stats().Documents; n != 51 {
		t.Errorf("%d documents, want 51", n)
	}
	wantIDs(t, ix, "zebra", "x1")
	st := f.Status()
	if !st.Ready || st.State != "ready" || st.Documents != 51 || st.AppliedSeq != s.maxSeq() || st.NewestSeq != s.maxSeq() || st.Lag != 0 || st.BuiltAt.IsZero() {
		t.Errorf("status %+v", st)
	}
}

func TestReadiness(t *testing.T) {
	s := newStore(t)
	s.put("a", "alpha")
	ix := newIndex(t)
	release := make(chan struct{})
	src := s.source()
	all := src.All
	src.All = func(ctx context.Context) iter.Seq2[search.Document, error] {
		<-release
		return all(ctx)
	}
	f, err := Start(ix, s.d, src, Options{Poll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Ready() || !errors.Is(f.Check(), ErrPreparing) {
		t.Error("ready before the first build")
	}
	if st := f.Status(); st.State != "building" || st.Ready {
		t.Errorf("status while building: %+v", st)
	}
	close(release)
	if err := f.WaitReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.Check() != nil {
		t.Error("not ready after the build")
	}
	wantIDs(t, ix, "alpha", "a")
}

// Each finished build logs one line with its figures.
func TestBuildLog(t *testing.T) {
	s := newStore(t)
	s.put("a", "alpha")
	ix := newIndex(t)
	var mu sync.Mutex
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &mu, w: &buf}, nil))
	f := start(t, s, ix, Options{Logger: log})
	catchUp(t, f)
	mu.Lock()
	defer mu.Unlock()
	var line map[string]any
	for l := range strings.Lines(buf.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err == nil && m["msg"] == "search index built" {
			line = m
		}
	}
	if line == nil || line["index"] != testIndex || line["documents"] != 1.0 || line["bytes"] == nil || line["bytes"].(float64) <= 0 || line["duration"] == nil {
		t.Errorf("build log line: %v (log %s)", line, buf.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// A rebuild runs in the background: while it streams, the status says
// building, searches answer from the old content, and the new content
// replaces it when the build ends.
func TestRebuildKeepsAnswering(t *testing.T) {
	s := newStore(t)
	s.put("a", "alpha")
	ix := newIndex(t)
	f := start(t, s, ix, Options{Poll: time.Hour})
	catchUp(t, f)
	first := f.Status()
	// Written behind the index's back, so only a rebuild finds it.
	s.exec(`INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', 'b', 'alpha')`)
	entered, release := make(chan struct{}), make(chan struct{})
	s.mu.Lock()
	s.duringAll = func() {
		close(entered)
		<-release
	}
	s.mu.Unlock()
	f.Rebuild()
	<-entered
	st := f.Status()
	if st.State != "building" || !st.Ready || f.Check() != nil {
		t.Errorf("status during the rebuild: %+v (check %v)", st, f.Check())
	}
	if !st.BuiltAt.Equal(first.BuiltAt) || st.Documents != 1 {
		t.Errorf("the old build's figures changed during the rebuild: %+v", st)
	}
	wantIDs(t, ix, "alpha", "a")
	close(release)
	catchUp(t, f)
	wantIDs(t, ix, "alpha", "a", "b")
	if st := f.Status(); st.State != "ready" || st.Documents != 2 || !st.BuiltAt.After(first.BuiltAt) {
		t.Errorf("status after the rebuild: %+v", st)
	}
}

// Changes committed while All streams, to a document already streamed and
// a new one, are in the index afterwards.
func TestChangeDuringLoad(t *testing.T) {
	s := newStore(t)
	s.put("a", "alpha")
	s.put("b", "bravo")
	s.duringAll = func() {
		s.put("a", "zebra")
		s.put("c", "charlie")
		s.del("b")
	}
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	wantIDs(t, ix, "zebra", "a")
	wantIDs(t, ix, "alpha")
	wantIDs(t, ix, "charlie", "c")
	wantIDs(t, ix, "bravo")
	if n := ix.Stats().Documents; n != 2 {
		t.Errorf("%d documents, want 2", n)
	}
}

func TestFollow(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)

	s.put("a", "alpha")
	s.put("b", "bravo")
	catchUp(t, f)
	wantIDs(t, ix, "alpha", "a")
	wantIDs(t, ix, "bravo", "b")

	s.put("a", "zulu")
	s.del("b")
	catchUp(t, f)
	wantIDs(t, ix, "alpha")
	wantIDs(t, ix, "zulu", "a")
	wantIDs(t, ix, "bravo")

	// A rolled-back transaction leaves neither data nor change.
	ctx := context.Background()
	before := s.maxSeq()
	boom := errors.New("boom")
	err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', 'r', 'rolled')`); err != nil {
			return err
		}
		if err := db.RecordSearchChange(ctx, tx, testIndex, "doc", "r"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	catchUp(t, f)
	wantIDs(t, ix, "rolled")
	if s.maxSeq() != before {
		t.Errorf("a rolled-back change left a row")
	}

	// One transaction naming a document three times: it is loaded once.
	s.mu.Lock()
	s.loads = nil
	s.mu.Unlock()
	if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', 'd', 'delta'), ('doc', 'e', 'echo')`); err != nil {
			return err
		}
		for _, id := range []string{"d", "e", "d", "d"} {
			if err := db.RecordSearchChange(ctx, tx, testIndex, "doc", id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	wantIDs(t, ix, "delta", "d")
	wantIDs(t, ix, "echo", "e")
	s.mu.Lock()
	loads := s.loads
	s.mu.Unlock()
	var all []Key
	for _, l := range loads {
		all = append(all, l...)
	}
	if !slices.Equal(all, []Key{{"doc", "d"}, {"doc", "e"}}) {
		t.Errorf("loads %v, want d and e once each", loads)
	}
}

// LoadBatch splits a pass's keys.
func TestLoadBatches(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{LoadBatch: 2, ReadBatch: 3})
	catchUp(t, f)
	ctx := context.Background()
	if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		for _, id := range []string{"a", "b", "c", "d", "e"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', ?, 'word')`, id); err != nil {
				return err
			}
			if err := db.RecordSearchChange(ctx, tx, testIndex, "doc", id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	wantIDs(t, ix, "word", "a", "b", "c", "d", "e")
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.loads {
		if len(l) > 2 {
			t.Errorf("a load of %d keys, LoadBatch 2", len(l))
		}
	}
}

// A commit wakes the feeder: no poll and no CatchUp needed.
func TestWakeUp(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	s.put("a", "alpha")
	deadline := time.Now().Add(10 * time.Second)
	for len(ids(ix, "alpha")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the change never arrived without a poll")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A change written outside db.Tx (another process) arrives by the poll.
func TestPoll(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{Poll: 10 * time.Millisecond})
	catchUp(t, f)
	ctx := context.Background()
	tx, err := s.d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', 'p', 'polled')`); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordSearchChange(ctx, tx, testIndex, "doc", "p"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(ids(ix, "polled")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the change never arrived by the poll")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A seq lower than the feeder's position that commits later is applied.
func TestLateLowerSeq(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	s.put("a", "alpha")
	catchUp(t, f)
	m := s.maxSeq()
	ctx := context.Background()
	row := func(seq int64, id, title string) {
		t.Helper()
		if err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', ?, ?)`, id, title); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO search_changes(seq, index_name, kind, ref_id, at) VALUES (?, ?, 'doc', ?, ?)`, seq, testIndex, id, time.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	row(m+5, "x", "xray")
	catchUp(t, f)
	wantIDs(t, ix, "xray", "x")
	if st := f.Status(); st.AppliedSeq != m+5 || st.Gaps != 4 {
		t.Errorf("status after a jump: applied %d (want %d), gaps %d (want 4)", st.AppliedSeq, m+5, st.Gaps)
	}
	row(m+2, "y", "yankee")
	catchUp(t, f)
	wantIDs(t, ix, "yankee", "y")
	if st := f.Status(); st.Gaps != 3 {
		t.Errorf("gaps %d after one filled, want 3", st.Gaps)
	}

	// Waited for no longer than GapWait.
	g := newIndex(t)
	clock := &fakeClock{now: time.Now()}
	f2 := start(t, s, g, Options{Now: clock.Now, GapWait: time.Minute})
	catchUp(t, f2)
	g0 := f2.Status().Gaps // the build seeds the recent missing numbers
	row(s.maxSeq()+3, "z", "zulu")
	catchUp(t, f2)
	if st := f2.Status(); st.Gaps != g0+2 {
		t.Errorf("gaps %d, want %d", st.Gaps, g0+2)
	}
	clock.add(2 * time.Minute)
	catchUp(t, f2)
	if st := f2.Status(); st.Gaps != 0 {
		t.Errorf("gaps %d after GapWait, want 0", st.Gaps)
	}
}

// On Postgres two writers really can commit out of seq order: one outside
// the writers' lock takes a number, another commits a higher one first.
func TestLateLowerSeqConcurrentPostgres(t *testing.T) {
	if db.TestPostgresURL() == "" {
		t.Skip(db.TestPostgresEnv + " not set: SQLite has one writer, so seqs commit in order")
	}
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	ctx := context.Background()
	raw, err := s.d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Rollback()
	if _, err := raw.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', 'late', 'tardy')`); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordSearchChange(ctx, raw, testIndex, "doc", "late"); err != nil {
		t.Fatal(err)
	}
	s.put("early", "prompt")
	catchUp(t, f)
	wantIDs(t, ix, "prompt", "early")
	wantIDs(t, ix, "tardy")
	if err := raw.Commit(); err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	wantIDs(t, ix, "tardy", "late")
}

func TestPruneAndRebuild(t *testing.T) {
	s := newStore(t)
	for _, id := range []string{"a", "b", "c", "d"} {
		s.put(id, "word")
	}
	ix := newIndex(t)
	f := start(t, s, ix, Options{PruneBatch: 2})
	catchUp(t, f)
	s.exec(`UPDATE search_changes SET at = 1`) // all a day and more old
	s.put("e", "word")
	catchUp(t, f)
	newest := s.maxSeq()
	ctx := context.Background()
	total := int64(0)
	for {
		n, err := f.Prune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n > 2 {
			t.Errorf("one pass deleted %d rows, PruneBatch 2", n)
		}
		if n == 0 {
			break
		}
		total += n
	}
	if total != 4 {
		t.Errorf("pruned %d rows, want the 4 old ones", total)
	}
	var left []int64
	rows, err := s.d.Query(`SELECT seq FROM search_changes ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n int64
		_ = rows.Scan(&n)
		left = append(left, n)
	}
	rows.Close()
	if !slices.Equal(left, []int64{newest}) {
		t.Errorf("rows left %v, want the recent one %d", left, newest)
	}

	f.Rebuild()
	catchUp(t, f)
	wantIDs(t, ix, "word", "a", "b", "c", "d", "e")

	// A restart after the prune builds the whole index too.
	g := newIndex(t)
	f2 := start(t, s, g, Options{})
	catchUp(t, f2)
	wantIDs(t, g, "word", "a", "b", "c", "d", "e")
}

// Prune spares rows a feeder of this process has not read, old or not.
func TestPruneSparesUnread(t *testing.T) {
	s := newStore(t)
	s.put("a", "word")
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	pos := f.Status().AppliedSeq
	// Another feeder on the same database, behind (it never reads: its
	// position is set by hand).
	lag := &Feeder{d: s.d}
	register(lag, 0)
	defer unregister(lag)
	s.exec(`UPDATE search_changes SET at = 1`)
	if n, err := f.Prune(context.Background()); err != nil || n != 0 {
		t.Errorf("pruned %d rows (%v) with a feeder at 0", n, err)
	}
	unregister(lag)
	s.put("b", "word")
	catchUp(t, f)
	s.exec(`UPDATE search_changes SET at = 1`)
	if n, err := f.Prune(context.Background()); err != nil || n != 1 {
		t.Errorf("pruned %d rows (%v), want the one below %d", n, err, pos)
	}
}

// A feeder that finds the rows after its position pruned by someone else
// rebuilds instead of missing them.
func TestRebuildWhenPositionPruned(t *testing.T) {
	s := newStore(t)
	s.put("a", "word")
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	pos := f.Status().AppliedSeq
	// Another process: no wake-up, then its prune passes our position.
	ctx := context.Background()
	tx, err := s.d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"b", "c"} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedtest_docs(kind, id, title) VALUES ('doc', ?, 'word')`, id); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordSearchChange(ctx, tx, testIndex, "doc", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM search_changes WHERE seq <= ?`, pos+1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	wantIDs(t, ix, "word", "a", "b", "c")
	if st := f.Status(); st.AppliedSeq != s.maxSeq() {
		t.Errorf("applied %d, want %d", st.AppliedSeq, s.maxSeq())
	}
}

// A feeder away longer than half the prune age rebuilds.
func TestRebuildWhenAway(t *testing.T) {
	s := newStore(t)
	s.put("a", "word")
	ix := newIndex(t)
	clock := &fakeClock{now: time.Now()}
	builds := 0
	src := s.source()
	all := src.All
	var mu sync.Mutex
	src.All = func(ctx context.Context) iter.Seq2[search.Document, error] {
		mu.Lock()
		builds++
		mu.Unlock()
		return all(ctx)
	}
	f, err := Start(ix, s.d, src, Options{Poll: time.Hour, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	catchUp(t, f)
	clock.add(13 * time.Hour)
	catchUp(t, f)
	mu.Lock()
	defer mu.Unlock()
	if builds != 2 {
		t.Errorf("%d builds, want 2", builds)
	}
}

// Close ends the feeder's goroutine.
func TestCloseLeavesNoGoroutine(t *testing.T) {
	s := newStore(t)
	s.put("a", "word")
	ix := newIndex(t)
	f, err := Start(ix, s.d, s.source(), Options{Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	catchUp(t, f)
	s.put("b", "word")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Close returns once run's deferred Done has run, which can be a few
	// instructions before the goroutine is gone, so give it a moment.
	var stacks string
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		buf := make([]byte, 1<<20)
		stacks = string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "feed.(*Feeder)") {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("a feeder goroutine outlived Close:\n%s", stacks)
			break
		}
	}
	if err := f.CatchUp(context.Background()); err == nil {
		t.Error("CatchUp after Close succeeded")
	}
	if _, ok := pruneBound(s.d); ok {
		t.Error("a closed feeder still bounds prunes")
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
