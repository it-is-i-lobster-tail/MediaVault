package library

import "encoding/json"

// Library kinds.
const (
	KindMovies  = "movies"
	KindShows   = "shows"
	KindYouTube = "youtube"
)

// Item kinds.
const (
	ItemMovie   = "movie"
	ItemSeries  = "series"
	ItemSeason  = "season"
	ItemEpisode = "episode"
	ItemVideo   = "video"
	ItemChannel = "channel"
	ItemExtra   = "extra"
)

// Folder is one library folder: a path relative to a named media root.
type Folder struct {
	ID   string // empty on input
	Root string
	Path string // clean, relative, '.' for the whole root
}

// Library is a library with its folders and item counts by item kind.
type Library struct {
	ID         string
	Name       string
	Kind       string
	Folders    []Folder
	ItemCounts map[string]int64
	CreatedAt  int64
	UpdatedAt  int64
}

// ArtworkRef points at an artwork row; the image URL is built from ID and
// ETag by the API.
type ArtworkRef struct {
	ID     string
	ETag   string
	Width  int64
	Height int64
}

// ItemArtwork holds the artwork refs of an item; nil when absent.
type ItemArtwork struct {
	Poster   *ArtworkRef
	Backdrop *ArtworkRef
	Thumb    *ArtworkRef
	Logo     *ArtworkRef
}

// UserData is the calling user's state on an item. On containers (series,
// season, channel) Played means every playable leaf below is played and
// UnplayedCount counts the rest; on leaves UnplayedCount is 0.
type UserData struct {
	Played        bool
	PlayCount     int64
	Favourite     bool
	PositionMs    int64
	LastPlayedAt  *int64
	UnplayedCount int64
}

// ItemSummary is an item as it appears in lists.
type ItemSummary struct {
	ID              string
	LibraryID       string
	Kind            string
	ParentID        string
	SeriesID        string
	SeriesTitle     string // episodes and seasons
	Title           string
	SortTitle       string
	OriginalTitle   string
	Year            *int
	Premiered       string
	RuntimeMs       *int64
	OfficialRating  string
	CommunityRating *float64
	SeasonNumber    *int
	IndexNumber     *int
	IndexNumberEnd  *int
	ExtraKind       string
	ChildCount      int64
	AddedAt         int64
	UpdatedAt       int64
	UserData        UserData
	Artwork         ItemArtwork
}

// ItemRef is a minimal link to another item.
type ItemRef struct {
	ID    string
	Title string
}

// NamedRef is a genre or studio.
type NamedRef struct {
	ID   string
	Name string
}

// NamedCount is a genre or studio with the number of visible items carrying it.
type NamedCount struct {
	ID        string
	Name      string
	ItemCount int64
}

// Credit is one person credited on an item.
type Credit struct {
	PersonID  string
	Name      string
	Role      string // actor | director | writer | producer | creator | guest
	Character string
	Position  int64
	Photo     *ArtworkRef
}

// Subtitle is an external subtitle file next to a media file.
type Subtitle struct {
	ID       string
	Format   string
	Language string
	Title    string
	Forced   bool
	SDH      bool
	Default  bool
}

// MediaPart is one media file of a version.
type MediaPart struct {
	MediaFileID string
	PartIndex   int64
	Container   string
	DurationMs  *int64
	BitRate     *int64
	Size        int64
	Probe       json.RawMessage // worker.ProbeResult as stored; nil until probed
	ProbeError  string
	Missing     bool
	Subtitles   []Subtitle
}

// Version is a named version of an item (empty Name = the default or only one), its
// parts in order.
type Version struct {
	Name  string
	Parts []MediaPart
}

// ItemDetail is an item with everything the detail screen needs.
type ItemDetail struct {
	ItemSummary
	Overview    string
	Tagline     string
	Ended       string
	Genres      []NamedRef
	Studios     []NamedRef
	People      []Credit
	ExternalIDs map[string]string
	Versions    []Version
	Seasons     []ItemSummary // series
	Extras      []ItemSummary
	Series      *ItemRef // season, episode
	Season      *ItemRef // episode
	PreviousID  string   // episode: previous episode in series order
	NextID      string   // episode: next episode in series order
}

// ItemsPage is one page of items.
type ItemsPage struct {
	Items      []ItemSummary
	NextCursor string // empty on the last page
}

// Person is a person with their photo.
type Person struct {
	ID       string
	Name     string
	SortName string
	Photo    *ArtworkRef
}

// PeoplePage is one page of people.
type PeoplePage struct {
	People     []Person
	NextCursor string
}

// SearchResult holds the items and people matching a query, best first.
type SearchResult struct {
	Items  []ItemSummary
	People []Person
}

// LatestSection is the newest additions of one library on the home screen.
type LatestSection struct {
	LibraryID   string
	LibraryName string
	LibraryKind string
	Items       []ItemSummary
}

// Home is the home screen.
type Home struct {
	ContinueWatching []ItemSummary
	NextUp           []ItemSummary
	Favourites       []ItemSummary
	Latest           []LatestSection
}

// Artwork is an artwork row.
type Artwork struct {
	ID        string
	ItemID    string
	PersonID  string
	Kind      string // poster | backdrop | thumb | logo | photo
	Source    string // 'local:<rel path>' | 'embedded' | 'frame'
	ETag      string
	Width     int64
	Height    int64
	UpdatedAt int64
}

// FileLocation addresses a file on a media root for serving bytes: open
// Root's os.Root, then FolderPath/RelPath inside it.
type FileLocation struct {
	ID         string
	LibraryID  string
	ItemID     string
	Root       string
	FolderPath string
	RelPath    string
	Size       int64 // media files only
	Mtime      int64 // media files only
	Container  string
	Format     string // subtitles only
}

// Scan states.
const (
	ScanQueued    = "queued"
	ScanRunning   = "running"
	ScanDone      = "done"
	ScanFailed    = "failed"
	ScanCancelled = "cancelled"
)

// What started a scan (Scan.Trigger).
const (
	// TriggerManual is an admin's request (the admin API, mediavaultctl).
	TriggerManual = "manual"
	// TriggerWatch is the file watcher, after changes in the library went
	// quiet.
	TriggerWatch = "watch"
	// TriggerSchedule is the periodic scan schedule.
	TriggerSchedule = "schedule"
)

// ScanCounters are the totals a scan reports.
type ScanCounters struct {
	FilesSeen    int64
	FilesAdded   int64
	FilesChanged int64
	FilesRemoved int64
	ItemsAdded   int64
	ItemsRemoved int64
}

// Scan is a scan row.
type Scan struct {
	ID         string
	LibraryID  string
	State      string
	StartedAt  *int64
	FinishedAt *int64
	ScanCounters
	Error     string
	CreatedAt int64
	// Trigger is what started the scan: TriggerManual, TriggerWatch or
	// TriggerSchedule.
	Trigger string
}

// ScansPage is one page of scans, newest first.
type ScansPage struct {
	Scans      []Scan
	NextCursor string
}

// ScanEntry is one line of a scan report.
type ScanEntry struct {
	ID       int64  // assigned on insert
	Severity string // info | warning | error
	Code     string
	RelPath  string
	Message  string
}

// ScanEntriesPage is one page of a scan report, in insertion order.
type ScanEntriesPage struct {
	Entries    []ScanEntry
	NextCursor string
}

// Counts are the totals for the admin status page.
type Counts struct {
	Libraries    int64
	ItemsByKind  map[string]int64
	Files        int64
	MissingFiles int64
}
