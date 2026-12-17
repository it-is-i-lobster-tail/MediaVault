package audiocore

// Per-account state kinds served by GET /v1/sync in addition to the catalog
// kinds listed with the sync handler: audiobook progress and bookmarks,
// episode progress and bookmarks, and the episode queue. Kept here (appended
// at init) so the sync handler itself is unchanged; see docs/api-conventions.md.
var stateSyncKinds = []string{"book_progress", "book_bookmark", "episode_progress", "episode_bookmark", "episode_queue"}

func init() { syncKinds = append(syncKinds, stateSyncKinds...) }
