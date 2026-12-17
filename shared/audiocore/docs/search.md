# Search in the audio host

`GET /v1/search` is for one product: `scope` is `music`, `audiobooks` or
`podcasts`, and the host (`shared/audiocore/search.go`) sends the request
to the one enabled module that names that scope. The client-facing rules
(matching, `kinds`, `score`, `503 preparing`) are in
[api-conventions.md](api-conventions.md#search) and the spec.

## What a module implements

A module that answers searches implements `audiocore.Searcher`:

```go
type Searcher interface {
	SearchScope() string   // audiocore.ScopeMusic, ScopeAudiobooks or ScopePodcasts
	SearchKinds() []string // the CatalogItem kinds its hits have
	Search(ctx context.Context, p Principal, q SearchQuery) ([]SearchHit, error)
}
```

The host has already checked everything in the request: `q.Text` is 1 to
200 bytes of user text (escape it if it goes near SQL), `q.Kinds` is empty
(every kind) or a subset of `SearchKinds`, `q.Limit` is 1 to 100. Return at
most `q.Limit` granted hits, best first, each with its `Item` (the
`CatalogItem` wrapper from `audiocore.Wrap`) and its `Score` in [0, 1].
The host drops a hit without an `Item` or of a kind the module did not
name, sorts by score (stably, so the module's order stands among equal
scores), cuts to the limit and adds `score` to each item. A disabled
module (`Conditional`) is a `404`.

Nothing in the interface is about the route's single scope: a later search
over several products calls each module the same way and merges by score,
which is why scores must be an index's own (`search.Hit.Score`), not a
position.

## Owning an in-memory index

A module moves its search to a `shared/search` index by handing the host
the index and its feed source from `Open`. The host does the rest: it
starts the feeder once every module is open (and only if the module is
enabled), answers `503 preparing` with `Retry-After` for the scope until
the first build has finished, wakes the feeder after each committed
`App.Write` that recorded a search change (`db.Tx` does it, so no write path
has to remember to), reports its status (`App.SearchStatus`), rebuilds on
request (`App.RebuildSearch(scope)`), and at `App.Close` stops the feeder
and closes the index before the modules close. A module without an index
is always ready.

```go
func (m *Module) Open(a *audiocore.App) error {
	m.app = a
	ix, err := search.New(search.Schema{Name: audiocore.ScopeMusic, Fields: []search.Field{
		{Name: "name", Weight: 1}, {Name: "artist", Weight: 0.6},
	}})
	if err != nil {
		return err
	}
	m.ix = ix
	return a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{
		Index: ix,
		Source: feed.Source{
			All:  m.allSearchDocs,  // every document, streamed; scope = library id
			Load: m.loadSearchDocs, // the current state of these keys; absent = deleted
		},
	})
}

// Every write of a searchable thing records it in the same transaction.
err := m.app.Write(ctx, func(tx *sql.Tx) error {
	// ... write the album ...
	return db.RecordSearchChange(ctx, tx, audiocore.ScopeMusic, "album", id)
})

func (m *Module) Search(ctx context.Context, p audiocore.Principal, q audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	hits := m.ix.Search(search.Query{Text: q.Text, Kinds: q.Kinds, Limit: q.Limit,
		Scopes: search.Scopes{IDs: grantedLibraries(p)}})
	// Load the CatalogItem of each hit (re-checking the grant), keep the order,
	// and copy h.Score into SearchHit.Score.
}
```

The index name passed to `RecordSearchChange` is the schema's name; use the
scope. A document's `Scope` is its library id, so `search.Scopes{IDs: ...}`
with the caller's grants does the access check; items visible to everyone
(the caller's own playlists are not) leave it empty. Per-account things
such as playlists can stay a database query beside the index. Tests call
`App.CatchUpSearch(ctx)` after a write instead of sleeping.

## Until each module moves

Music, audiobooks and podcasts still search their FTS5 / `tsvector` tables
through `App.SearchMatch` (see [storage.md](storage.md)). Their scores are
provisional: they restate the database's order as `(n-i)/n` for the i-th
of n hits, so they are monotonic with the order but mean nothing across
products.
