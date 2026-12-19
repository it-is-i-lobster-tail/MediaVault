package downloads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Limits.
const (
	maxItems            = 100
	maxFilesPerDownload = 1000
	maxDownloads        = 500 // per device
	maxConfirm          = 5000
	maxWait             = 30
)

var (
	downloadKinds = map[string]bool{"music_track": true, "album": true, "playlist": true, "book": true, "episode": true}
	states        = map[string]bool{"queued": true, "transcoding": true, "ready": true, "failed": true, "stale": true}
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	cursorPattern = regexp.MustCompile(`^([0-9]{1,19})_([A-Za-z0-9_-]{1,64})$`)

	errNotReady = audiocore.Problem{Status: 409, Code: "download_not_ready"}
	errRevision = audiocore.Problem{Status: 409, Code: "media_revision_changed"}
	errDigest   = audiocore.Problem{Status: 409, Code: "digest_mismatch"}
	errLimit    = audiocore.Problem{Status: 409, Code: "download_limit"}
	errTooLarge = audiocore.Problem{Status: 413, Code: "download_too_large"}
)

// ServeProfile is the audiocore.ProfileServer entry point for every kind's
// audio route.
func (m *Module) ServeProfile(w http.ResponseWriter, r *http.Request, p audiocore.Principal, ref audiocore.MediaRef) error {
	return m.svc.ServeProfile(w, r, p, ref)
}

// ---------------------------------------------------------- representations

func (m *Module) trackRepresentations(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	v, e := m.svc.Representations(r.Context(), p, audiocore.MediaRef{Kind: audiocore.KindMusic, ID: r.PathValue("id")})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]any{"track_id": v.ID, "audio_version": v.MediaRevision, "representations": v.Representations,
		"duration_ms": v.DurationMS, "live_streaming": v.LiveStreaming})
	return nil
}

func (m *Module) episodeRepresentations(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	v, e := m.svc.Representations(r.Context(), p, audiocore.MediaRef{Kind: audiocore.KindPodcast, ID: r.PathValue("id")})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]any{"episode_id": v.ID, "edition_id": v.EditionID, "media_revision": v.MediaRevision, "representations": v.Representations,
		"duration_ms": v.DurationMS, "live_streaming": v.LiveStreaming})
	return nil
}

type bookTrack struct {
	TrackID         string                          `json:"track_id"`
	MediaRevision   string                          `json:"media_revision"`
	DurationMS      int64                           `json:"duration_ms"`
	Representations []audiotranscode.Representation `json:"representations"`
}

type bookTotal struct {
	Profile        string `json:"profile"`
	EstimatedBytes int64  `json:"estimated_bytes"`
	ReadyTracks    int    `json:"ready_tracks"`
	TotalTracks    int    `json:"total_tracks"`
}

func (m *Module) bookRepresentations(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	refs, e := m.app.ExpandDownload(r.Context(), p, "book", r.PathValue("id"))
	if e != nil {
		return e
	}
	tracks := []bookTrack{}
	totals := []bookTotal{}
	index := map[string]int{}
	live := false
	for _, ref := range refs {
		v, e := m.svc.Representations(r.Context(), p, ref)
		var prob audiocore.Problem
		if errors.As(e, &prob) && prob.Status == 409 {
			continue // unavailable track
		}
		if e != nil {
			return e
		}
		live = v.LiveStreaming
		tracks = append(tracks, bookTrack{v.ID, v.MediaRevision, v.DurationMS, v.Representations})
		for _, rep := range v.Representations {
			i, ok := index[rep.Profile]
			if !ok {
				i = len(totals)
				index[rep.Profile] = i
				totals = append(totals, bookTotal{Profile: rep.Profile})
			}
			t := &totals[i]
			t.TotalTracks++
			if rep.Ready && rep.ExactBytes != nil {
				t.ReadyTracks++
				t.EstimatedBytes += *rep.ExactBytes
			} else {
				t.EstimatedBytes += rep.EstimatedBytes
			}
		}
	}
	audiocore.JSON(w, 200, map[string]any{"book_id": r.PathValue("id"), "tracks": tracks, "totals": totals, "live_streaming": live})
	return nil
}

// ---------------------------------------------------------------- views

// Download is the contract's Download (Files nil renders a DownloadSummary).
type Download struct {
	ID             string    `json:"id"`
	DeviceID       string    `json:"device_id"`
	Kind           string    `json:"kind"`
	ItemID         string    `json:"item_id"`
	Profile        string    `json:"profile"`
	State          string    `json:"state"`
	Revision       string    `json:"revision"`
	FilesTotal     int       `json:"files_total"`
	FilesReady     int       `json:"files_ready"`
	EstimatedBytes int64     `json:"estimated_bytes"`
	Bytes          *int64    `json:"bytes"`
	FailureCode    *string   `json:"failure_code"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	Files          []File    `json:"files,omitempty"`

	account string
}

// File is the contract's DownloadFile.
type File struct {
	FileID         string     `json:"file_id"`
	Kind           string     `json:"kind"`
	ItemID         string     `json:"item_id"`
	MediaVersion   string     `json:"media_version"`
	EditionID      string     `json:"edition_id,omitempty"`
	Ordinal        int        `json:"ordinal"`
	Profile        string     `json:"profile"`
	Codec          string     `json:"codec"`
	Container      string     `json:"container"`
	MIME           string     `json:"mime_type"`
	BitrateKbps    int64      `json:"bitrate_kbps"`
	State          string     `json:"state"`
	EstimatedBytes int64      `json:"estimated_bytes"`
	Bytes          *int64     `json:"bytes"`
	SHA256         *string    `json:"sha256"`
	URL            string     `json:"url"`
	ConfirmedAt    *time.Time `json:"confirmed_at"`
	FailureCode    *string    `json:"failure_code"`

	mediaKind string
	libraryID string
	key       string
}

// ETag of a download: its revision, which changes on every state change.
func (d Download) ETag() string { return httprange.ETag(d.Revision) }

func ts(ns int64) time.Time { return time.Unix(0, ns).UTC().Truncate(time.Second) }

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// load reads one download. device "" allows any device of the account.
// With reconcile, every file is first brought up to date with its source,
// the grant and the cache.
func (m *Module) load(ctx context.Context, p audiocore.Principal, id, device string, files bool) (Download, error) {
	if !idPattern.MatchString(id) {
		return Download{}, sql.ErrNoRows
	}
	q := "SELECT account,device FROM audio_downloads WHERE id=? AND account=?"
	args := []any{id, p.AccountID}
	if device != "" {
		q += " AND device=?"
		args = append(args, device)
	}
	q, args = m.notOff(ctx, "kind", q, args)
	var account, dev string
	if e := m.app.Read().QueryRowContext(ctx, q, args...).Scan(&account, &dev); e != nil {
		return Download{}, e
	}
	if e := m.reconcile(ctx, p, id); e != nil {
		return Download{}, e
	}
	d, e := m.read(ctx, id, files)
	if e == nil {
		m.app.TouchDownloadKind(ctx, d.Kind)
	}
	return d, e
}

// read renders a download from the database without reconciling.
func (m *Module) read(ctx context.Context, id string, withFiles bool) (Download, error) {
	var d Download
	var created, updated int64
	e := m.app.Read().QueryRowContext(ctx, "SELECT id,account,device,kind,item_id,profile,state,revision,created_ns,updated_ns FROM audio_downloads WHERE id=?", id).
		Scan(&d.ID, &d.account, &d.DeviceID, &d.Kind, &d.ItemID, &d.Profile, &d.State, &d.Revision, &created, &updated)
	if e != nil {
		return Download{}, e
	}
	d.CreatedAt, d.UpdatedAt = ts(created), ts(updated)
	fs, e := m.files(ctx, id)
	if e != nil {
		return Download{}, e
	}
	var total int64
	complete := true
	for _, f := range fs {
		d.FilesTotal++
		d.EstimatedBytes += f.EstimatedBytes
		if f.State == "ready" && f.Bytes != nil {
			d.FilesReady++
			total += *f.Bytes
		} else {
			complete = false
		}
		if d.FailureCode == nil && f.FailureCode != nil && (f.State == "failed" || f.State == "stale") {
			d.FailureCode = f.FailureCode
		}
	}
	if complete && d.FilesTotal > 0 {
		d.Bytes = &total
	}
	if withFiles {
		d.Files = fs
		if d.Files == nil {
			d.Files = []File{}
		}
	}
	return d, nil
}

func (m *Module) files(ctx context.Context, id string) ([]File, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT id,ordinal,kind,media_kind,item_id,library_id,source_digest,profile,codec,container,mime,bitrate_kbps,
 state,failure_code,estimated_bytes,bytes,sha256,cache_key,confirmed_ns,edition_id FROM download_files WHERE download_id=? ORDER BY ordinal`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []File
	for rows.Next() {
		var f File
		var code, sum string
		var size, confirmed int64
		if e := rows.Scan(&f.FileID, &f.Ordinal, &f.Kind, &f.mediaKind, &f.ItemID, &f.libraryID, &f.MediaVersion, &f.Profile, &f.Codec, &f.Container, &f.MIME,
			&f.BitrateKbps, &f.State, &code, &f.EstimatedBytes, &size, &sum, &f.key, &confirmed, &f.EditionID); e != nil {
			return nil, e
		}
		f.FailureCode = strp(code)
		if f.State == "ready" {
			f.Bytes, f.SHA256 = &size, &sum
		}
		if confirmed != 0 {
			t := ts(confirmed)
			f.ConfirmedAt = &t
		}
		f.URL = "/v1/me/downloads/" + id + "/files/" + f.FileID
		out = append(out, f)
	}
	return out, rows.Err()
}

// reconcile brings every non-final file of a download up to date.
func (m *Module) reconcile(ctx context.Context, p audiocore.Principal, id string) error {
	fs, e := m.files(ctx, id)
	if e != nil {
		return e
	}
	var account string
	if e := m.app.Read().QueryRowContext(ctx, "SELECT account FROM audio_downloads WHERE id=?", id).Scan(&account); e != nil {
		return e
	}
	owner := p
	owner.Download = false
	if account != p.AccountID {
		owner.AccountID = account
		owner.Scope, e = m.app.Access.For(ctx, account, 0)
		if e != nil {
			return e
		}
	}
	for _, f := range fs {
		if e := m.reconcileFile(ctx, owner, f); e != nil {
			return e
		}
	}
	return nil
}

func (m *Module) reconcileFile(ctx context.Context, p audiocore.Principal, f File) error {
	if f.State == "stale" || f.State == "failed" {
		return nil
	}
	ref := audiocore.MediaRef{Kind: f.mediaKind, ID: f.ItemID}
	mf, e := m.app.ResolveMedia(ctx, p, ref)
	var prob audiocore.Problem
	switch {
	case errors.Is(e, sql.ErrNoRows) || errors.As(e, &prob) && prob.Status == 404:
		code := "item_removed"
		if !p.Scope.SeesLibrary(f.libraryID) {
			code = "access_revoked"
		}
		m.stale(ctx, f.FileID, code)
		return nil
	case errors.As(e, &prob) && prob.Status == 409:
		m.stale(ctx, f.FileID, sourceGone(prob.Code))
		return nil
	case e != nil:
		return e
	case !p.CanDownload(mf.LibraryID, mf.TitleID):
		m.stale(ctx, f.FileID, "access_revoked")
		return nil
	case mf.Digest != f.MediaVersion:
		m.stale(ctx, f.FileID, "media_revision_changed")
		return nil
	}
	if f.key == "" {
		return nil // passthrough: ready since creation
	}
	if f.State == "ready" {
		if _, ok := m.svc.Cache.Peek(f.key); ok || f.ConfirmedAt != nil {
			return nil
		}
		// Evicted before the device fetched it: produce it again.
		m.unpin(f.FileID)
		m.setFile(ctx, f.FileID, "queued", "", nil, "state='ready' AND confirmed_ns=0")
	}
	switch state, msg := m.svc.JobState(f.key); state {
	case "ready":
		if ent, ok := m.svc.Cache.Peek(f.key); ok {
			m.setFile(ctx, f.FileID, "ready", "", &ent, pendingFile)
			m.forgetHold(f.FileID)
			return nil
		}
		m.ensureFile(ctx, p, f.FileID, ref, f.MediaVersion, f.Profile, f.key)
	case "failed":
		m.fail(ctx, f.FileID, msg)
		m.forgetHold(f.FileID)
	case "running":
		m.setFile(ctx, f.FileID, "transcoding", "", nil, pendingFile)
		m.ensureFile(ctx, p, f.FileID, ref, f.MediaVersion, f.Profile, f.key)
	default:
		m.ensureFile(ctx, p, f.FileID, ref, f.MediaVersion, f.Profile, f.key)
	}
	return nil
}

func (m *Module) stale(ctx context.Context, file, code string) {
	m.setFile(ctx, file, "stale", code, nil, "")
	m.forgetFile(file)
}

func errCode(e error) string {
	var p audiocore.Problem
	if errors.As(e, &p) {
		return p.Code
	}
	return "encode_failed"
}

// ---------------------------------------------------------------- responses

// respond runs a state-changing handler body and writes its result.
// Idempotency-Key handling wraps these routes in core (App.Idempotent).
func respond(w http.ResponseWriter, run func() (int, any, error)) error {
	status, body, e := run()
	if e != nil {
		return e
	}
	write(w, status, body)
	return nil
}

func write(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	audiocore.JSON(w, status, body)
}

// ---------------------------------------------------------------- create

type itemRequest struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Profile string `json:"profile"`
}

type createRequest struct {
	Items []itemRequest `json:"items"`
}

type plannedFile struct {
	ref audiocore.MediaRef
	m   audiocore.MediaFile
	src audiotranscode.SourceInfo
	rep audiotranscode.Representation
	key string
}

func (m *Module) create(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var req createRequest
	if e := audiocore.DecodeBody(r, &req); e != nil {
		return e
	}
	if len(req.Items) == 0 || len(req.Items) > maxItems {
		return audiocore.ErrInvalid
	}
	for _, it := range req.Items {
		if !downloadKinds[it.Kind] || !idPattern.MatchString(it.ID) || !audiotranscode.ValidRequestProfile(it.Profile) {
			return audiocore.ErrInvalid
		}
	}
	return respond(w, func() (int, any, error) {
		ids, e := m.createAll(r.Context(), p, req.Items)
		if e != nil {
			return 0, nil, e
		}
		out := []Download{}
		for _, id := range ids {
			d, e := m.load(r.Context(), p, id, p.DeviceID, true)
			if e != nil {
				return 0, nil, e
			}
			out = append(out, d)
		}
		m.broadcast()
		return 201, map[string]any{"downloads": out}, nil
	})
}

// plannedDownload is one requested item: an existing active download of it,
// or the files of a new one.
type plannedDownload struct {
	it       itemRequest
	id       string // existing or new download ID
	existing bool
	files    []plannedFile
	fileIDs  []string
}

// createAll is all-or-nothing: every item is validated, expanded and
// planned first, then every new download is created in one transaction
// (including the per-device limit for all of them). Each item answers with
// the device's existing active download of the same item and profile when
// there is one; repeated items in one request answer the same download.
func (m *Module) createAll(ctx context.Context, p audiocore.Principal, items []itemRequest) ([]string, error) {
	plans := make([]*plannedDownload, 0, len(items))
	byItem := map[itemRequest]*plannedDownload{}
	order := make([]*plannedDownload, 0, len(items))
	for _, it := range items {
		if pd, ok := byItem[it]; ok {
			order = append(order, pd)
			continue
		}
		pd, e := m.plan(ctx, p, it)
		if e != nil {
			return nil, e
		}
		byItem[it] = pd
		plans = append(plans, pd)
		order = append(order, pd)
	}
	now := time.Now().UnixNano()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		fresh := 0
		for _, pd := range plans {
			if pd.existing {
				continue
			}
			// Re-check inside the writer: a concurrent identical request wins.
			var dup string
			if e := tx.QueryRowContext(ctx, "SELECT id FROM audio_downloads WHERE account=? AND device=? AND kind=? AND item_id=? AND profile=? AND state NOT IN ('failed','stale') LIMIT 1",
				p.AccountID, p.DeviceID, pd.it.Kind, pd.it.ID, pd.it.Profile).Scan(&dup); e == nil {
				pd.id, pd.existing = dup, true
				continue
			} else if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			fresh++
		}
		var n int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM audio_downloads WHERE device=?", p.DeviceID).Scan(&n); e != nil {
			return e
		}
		if fresh > 0 && n+fresh > maxDownloads {
			return errLimit
		}
		for _, pd := range plans {
			if pd.existing {
				continue
			}
			if e := m.insert(ctx, tx, p, pd, now); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return nil, e // nothing was created
	}
	for _, pd := range plans {
		if pd.existing {
			continue
		}
		m.start(ctx, p, pd)
		m.app.Metrics.Counter("downloads_created").Add(1)
	}
	ids := make([]string, len(order))
	for i, pd := range order {
		ids[i] = pd.id
	}
	return ids, nil
}

// Recheck every file of the original snapshot, including playlist entries
// that might no longer appear in a fresh expansion.
func (m *Module) checkReplay(ctx context.Context, p audiocore.Principal, body []byte) error {
	var result struct {
		Downloads []Download `json:"downloads"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}
	for _, d := range result.Downloads {
		if err := m.checkFiles(ctx, p, d.ID); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) checkFiles(ctx context.Context, p audiocore.Principal, id string) error {
	files, err := m.files(ctx, id)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return audiocore.ErrNotFound
	}
	p.Download = true
	for _, file := range files {
		if _, err = m.app.ResolveMedia(ctx, p, audiocore.MediaRef{Kind: file.mediaKind, ID: file.ItemID}); err != nil {
			return err
		}
	}
	return nil
}

// plan finds the device's active download of the item, or expands and plans
// a new one without writing anything.
func (m *Module) plan(ctx context.Context, p audiocore.Principal, it itemRequest) (*plannedDownload, error) {
	pd := &plannedDownload{it: it}
	if slices.Contains(m.app.DownloadKindsOff(ctx), it.Kind) {
		return nil, audiocore.ErrNotFound // as for a module that is not enabled
	}
	m.app.TouchDownloadKind(ctx, it.Kind)
	p.Download = true
	e := m.app.Read().QueryRowContext(ctx, "SELECT id FROM audio_downloads WHERE account=? AND device=? AND kind=? AND item_id=? AND profile=? AND state NOT IN ('failed','stale') ORDER BY created_ns DESC LIMIT 1",
		p.AccountID, p.DeviceID, it.Kind, it.ID, it.Profile).Scan(&pd.id)
	if e == nil {
		// An existing plan may predate a share change or the expiry sweep.
		if err := m.checkFiles(ctx, p, pd.id); err != nil {
			return nil, err
		}
		pd.existing = true
		return pd, nil
	} else if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	refs, e := m.app.ExpandDownload(ctx, p, it.Kind, it.ID)
	if e != nil {
		return nil, e
	}
	if len(refs) > maxFilesPerDownload {
		return nil, errTooLarge
	}
	pd.files = make([]plannedFile, 0, len(refs))
	for _, ref := range refs {
		f := plannedFile{ref: ref}
		if f.m, e = m.app.ResolveMedia(ctx, p, ref); e != nil {
			return nil, e
		}
		var plan []audiotranscode.Representation
		if f.src, plan, e = m.svc.PlanFor(ctx, ref, f.m); e != nil {
			return nil, e
		}
		f.rep = audiotranscode.Effective(plan, it.Profile)
		if !f.rep.Passthrough {
			f.key = m.svc.Key(f.src, f.rep)
		}
		pd.files = append(pd.files, f)
	}
	pd.id = audiocore.NewID()
	return pd, nil
}

func (m *Module) insert(ctx context.Context, tx *sql.Tx, p audiocore.Principal, pd *plannedDownload, now int64) error {
	it := pd.it
	if _, e := tx.ExecContext(ctx, "INSERT INTO audio_downloads(id,account,device,kind,item_id,profile,state,revision,created_ns,updated_ns) VALUES(?,?,?,?,?,?,?,?,?,?)",
		pd.id, p.AccountID, p.DeviceID, it.Kind, it.ID, it.Profile, "queued", audiocore.NewID(), now, now); e != nil {
		return e
	}
	pd.fileIDs = make([]string, len(pd.files))
	for i, f := range pd.files {
		state, size, digest := "queued", int64(0), ""
		if f.rep.Passthrough {
			state, size, digest = "ready", f.m.Size, f.m.Digest
		}
		pd.fileIDs[i] = audiocore.NewID()
		if _, e := tx.ExecContext(ctx, `INSERT INTO download_files(title_id,id,download_id,ordinal,kind,media_kind,item_id,library_id,source_digest,profile,codec,container,mime,
 bitrate_kbps,estimated_bytes,cache_key,state,bytes,sha256,edition_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, f.m.TitleID, pd.fileIDs[i], pd.id, i, audiotranscode.FileKind(f.ref.Kind), f.ref.Kind,
			f.ref.ID, f.m.LibraryID, f.m.Digest, f.rep.Profile, apiCodec(f.rep.Codec), f.rep.Container, f.rep.MIME, (f.rep.BitRate+500)/1000, f.rep.EstimatedBytes,
			f.key, state, size, digest, f.m.EditionID); e != nil {
			return e
		}
	}
	return refresh(ctx, tx, pd.id)
}

// start pins cached files and queues the rest of a newly created download.
func (m *Module) start(ctx context.Context, p audiocore.Principal, pd *plannedDownload) {
	for i, f := range pd.files {
		if f.key == "" {
			continue
		}
		if ent, ok := m.svc.Cache.Peek(f.key); ok {
			m.setFile(ctx, pd.fileIDs[i], "ready", "", &ent, pendingFile)
			continue
		}
		_, release, e := m.svc.Ensure(ctx, f.ref, p.AccountID, f.m, f.src, f.rep, audiotranscode.PriorityDownload, true)
		if e != nil {
			m.fail(ctx, pd.fileIDs[i], errCode(e))
			continue
		}
		m.hold(pd.fileIDs[i], release)
	}
}

func apiCodec(c string) string {
	if strings.HasPrefix(c, "pcm_") {
		return "pcm"
	}
	return c
}

// ---------------------------------------------------------------- read

// get supports long polling: with If-None-Match naming the current ETag
// and wait=N (1-30), the response is held until the revision changes (200)
// or N seconds pass (304). Without wait, a matching If-None-Match is 304.
// The poll is keyed to a revision the client holds, so "*" (no revision)
// is answered 200 at once.
func (m *Module) get(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	id := r.PathValue("id")
	ctx := r.Context()
	wait := 0
	if s := r.URL.Query().Get("wait"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 0 || n > maxWait || strconv.Itoa(n) != s {
			return audiocore.ErrInvalid
		}
		wait = n
	}
	d, e := m.load(ctx, p, id, p.DeviceID, true)
	if e != nil {
		return e
	}
	if httprange.NamesTag(r.Header, d.ETag()) && wait > 0 {
		deadline := time.NewTimer(time.Duration(wait) * time.Second)
		defer deadline.Stop()
		// Subscribe before reloading so a local commit cannot be missed.
		ch := m.waitChan()
		if d, e = m.load(ctx, p, id, p.DeviceID, true); e != nil {
			return e
		}
		for httprange.NamesTag(r.Header, d.ETag()) {
			expired := false
			select {
			case <-ch:
			case <-deadline.C:
				expired = true
			case <-ctx.Done():
				return ctx.Err()
			}
			ch = m.waitChan()
			if d, e = m.load(ctx, p, id, p.DeviceID, true); e != nil {
				return e
			}
			if expired {
				break
			}
		}
	}
	w.Header().Set("ETag", d.ETag())
	if httprange.NamesTag(r.Header, d.ETag()) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	audiocore.JSON(w, 200, d)
	return nil
}

type page struct {
	limit  int
	after  int64
	afterI string
}

// query parses a list route's query strictly (audiocore.StrictQuery): a
// malformed escape, a repeated or unknown key is 400 invalid_request.
func query(r *http.Request, allowed ...string) (url.Values, error) {
	return audiocore.StrictQuery(r.URL.RawQuery, allowed...)
}

func parsePage(q url.Values) (page, error) {
	pg := page{limit: 50}
	if s := q.Get("limit"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 1 || n > 100 {
			return pg, audiocore.ErrInvalid
		}
		pg.limit = n
	}
	if c := q.Get("cursor"); c != "" {
		mm := cursorPattern.FindStringSubmatch(c)
		if mm == nil {
			return pg, audiocore.ErrInvalid
		}
		n, e := strconv.ParseInt(mm[1], 10, 64)
		if e != nil {
			return pg, audiocore.ErrInvalid
		}
		pg.after, pg.afterI = n, mm[2]
	}
	return pg, nil
}

func (pg page) where(q string, args []any) (string, []any) {
	if pg.afterI != "" {
		q += " AND (d.created_ns<? OR (d.created_ns=? AND d.id<?))"
		args = append(args, pg.after, pg.after, pg.afterI)
	}
	return q + " ORDER BY d.created_ns DESC, d.id DESC LIMIT ?", append(args, pg.limit+1)
}

// notOff adds to q the condition that leaves out downloads of the kinds
// the request of ctx may not see (audiocore.DownloadKindsOff), in the
// query itself so that pages and cursors never count them.
func (m *Module) notOff(ctx context.Context, col, q string, args []any) (string, []any) {
	off := m.app.DownloadKindsOff(ctx)
	if len(off) == 0 {
		return q, args
	}
	q += " AND " + col + " NOT IN (?" + strings.Repeat(",?", len(off)-1) + ")"
	for _, k := range off {
		args = append(args, k)
	}
	return q, args
}

func (m *Module) list(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	q, e := query(r, "limit", "cursor", "device", "state")
	if e != nil {
		return e
	}
	pg, e := parsePage(q)
	if e != nil {
		return e
	}
	sql := "SELECT d.id,d.created_ns FROM audio_downloads d WHERE d.account=?"
	args := []any{p.AccountID}
	switch q.Get("device") {
	case "", "self":
		sql += " AND d.device=?"
		args = append(args, p.DeviceID)
	case "all":
	default:
		return audiocore.ErrInvalid
	}
	if s := q.Get("state"); s != "" {
		if !states[s] {
			return audiocore.ErrInvalid
		}
		sql += " AND d.state=?"
		args = append(args, s)
	}
	sql, args = m.notOff(r.Context(), "d.kind", sql, args)
	sql, args = pg.where(sql, args)
	out, next, e := m.page(r.Context(), sql, args, pg.limit, func(id string) (Download, error) {
		if e := m.reconcile(r.Context(), p, id); e != nil {
			return Download{}, e
		}
		return m.read(r.Context(), id, false)
	})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]any{"downloads": out, "next_cursor": next})
	return nil
}

func (m *Module) page(ctx context.Context, q string, args []any, limit int, render func(string) (Download, error)) ([]Download, string, error) {
	rows, e := m.app.Read().QueryContext(ctx, q, args...)
	if e != nil {
		return nil, "", e
	}
	type row struct {
		id      string
		created int64
	}
	var all []row
	for rows.Next() {
		var x row
		if e := rows.Scan(&x.id, &x.created); e != nil {
			rows.Close()
			return nil, "", e
		}
		all = append(all, x)
	}
	rows.Close()
	next := ""
	if len(all) > limit {
		all = all[:limit]
		last := all[len(all)-1]
		next = strconv.FormatInt(last.created, 10) + "_" + last.id
	}
	out := []Download{}
	for _, x := range all {
		d, e := render(x.id)
		if errors.Is(e, sql.ErrNoRows) {
			continue // deleted meanwhile
		}
		if e != nil {
			return nil, "", e
		}
		out = append(out, d)
	}
	return out, next, nil
}

func (m *Module) file(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	ctx := r.Context()
	p.Download = true
	d, e := m.load(ctx, p, r.PathValue("id"), p.DeviceID, true)
	if e != nil {
		return e
	}
	var f *File
	for i := range d.Files {
		if d.Files[i].FileID == r.PathValue("file") {
			f = &d.Files[i]
		}
	}
	if f == nil {
		return audiocore.ErrNotFound
	}
	switch f.State {
	case "stale":
		return errRevision
	case "ready":
	default:
		w.Header().Set("Retry-After", "5")
		return errNotReady
	}
	ref := audiocore.MediaRef{Kind: f.mediaKind, ID: f.ItemID}
	w.Header().Set(audiotranscode.HeaderProfile, f.Profile)
	w.Header().Set(audiotranscode.HeaderMediaRevision, f.MediaVersion)
	if f.key == "" {
		mf, e := m.app.ResolveMedia(ctx, p, ref)
		if e != nil {
			return e
		}
		if mf.Digest != f.MediaVersion {
			return errRevision
		}
		return m.svc.ServeSource(w, r, p, ref, mf)
	}
	if f.SHA256 == nil || *f.SHA256 == "" || f.Bytes == nil {
		return errRevision
	}
	e = m.svc.ServeDownload(w, r, p, ref, f.MediaVersion, f.key, *f.SHA256, *f.Bytes)
	if audiotranscode.EntryGone(e) {
		m.unpin(f.FileID)
		m.setFile(ctx, f.FileID, "queued", "", nil, "state='ready' AND confirmed_ns=0")
		m.reconcileFile(ctx, p, File{FileID: f.FileID, mediaKind: f.mediaKind, ItemID: f.ItemID, MediaVersion: f.MediaVersion, Profile: f.Profile, key: f.key,
			State: "queued", libraryID: f.libraryID})
		w.Header().Set("Retry-After", "5")
		return errNotReady
	}
	return e
}

// ---------------------------------------------------------------- confirm, delete

type confirmRequest struct {
	Files []struct {
		FileID string `json:"file_id"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (m *Module) confirm(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var req confirmRequest
	if e := audiocore.DecodeBody(r, &req); e != nil {
		return e
	}
	if len(req.Files) == 0 || len(req.Files) > maxConfirm {
		return audiocore.ErrInvalid
	}
	for _, f := range req.Files {
		if !idPattern.MatchString(f.FileID) || !shaPattern.MatchString(f.SHA256) {
			return audiocore.ErrInvalid
		}
	}
	ctx := r.Context()
	id := r.PathValue("id")
	return respond(w, func() (int, any, error) {
		d, e := m.load(ctx, p, id, p.DeviceID, true)
		if e != nil {
			return 0, nil, e
		}
		byID := map[string]File{}
		for _, f := range d.Files {
			byID[f.FileID] = f
		}
		for _, c := range req.Files {
			f, ok := byID[c.FileID]
			switch {
			case !ok:
				return 0, nil, audiocore.ErrNotFound
			case f.State != "ready" || f.SHA256 == nil:
				return 0, nil, errNotReady
			case *f.SHA256 != c.SHA256:
				return 0, nil, errDigest
			}
		}
		now := time.Now().UnixNano()
		if e := m.app.Write(ctx, func(tx *sql.Tx) error {
			if e := audiocore.Alive(ctx, tx, p); e != nil {
				return e
			}
			for _, c := range req.Files {
				if _, e := tx.ExecContext(ctx, "UPDATE download_files SET confirmed_ns=? WHERE id=? AND download_id=? AND confirmed_ns=0", now, c.FileID, id); e != nil {
					return e
				}
			}
			return refresh(ctx, tx, id)
		}); e != nil {
			return 0, nil, e
		}
		for _, c := range req.Files {
			m.unpin(c.FileID)
		}
		m.broadcast()
		if d, e = m.load(ctx, p, id, p.DeviceID, true); e == nil {
			w.Header().Set("ETag", d.ETag())
		}
		return 200, d, e
	})
}

func (m *Module) remove(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	ctx := r.Context()
	id := r.PathValue("id")
	return respond(w, func() (int, any, error) {
		var files []string
		e := m.app.Write(ctx, func(tx *sql.Tx) error {
			if e := audiocore.Alive(ctx, tx, p); e != nil {
				return e
			}
			q, args := m.notOff(ctx, "kind", "SELECT 1 FROM audio_downloads WHERE id=? AND account=? AND device=?", []any{id, p.AccountID, p.DeviceID})
			var one int
			if e := tx.QueryRowContext(ctx, q, args...).Scan(&one); e != nil {
				return e
			}
			rows, e := tx.QueryContext(ctx, "SELECT f.id FROM download_files f JOIN audio_downloads d ON d.id=f.download_id WHERE d.id=? AND d.account=? AND d.device=?", id, p.AccountID, p.DeviceID)
			if e != nil {
				return e
			}
			for rows.Next() {
				var f string
				if e := rows.Scan(&f); e != nil {
					rows.Close()
					return e
				}
				files = append(files, f)
			}
			rows.Close()
			if _, e := tx.ExecContext(ctx, "DELETE FROM download_files WHERE download_id IN (SELECT id FROM audio_downloads WHERE id=? AND account=? AND device=?)", id, p.AccountID, p.DeviceID); e != nil {
				return e
			}
			res, e := tx.ExecContext(ctx, "DELETE FROM audio_downloads WHERE id=? AND account=? AND device=?", id, p.AccountID, p.DeviceID)
			if e != nil {
				return e
			}
			if n, e := res.RowsAffected(); e != nil || n != 1 {
				return errors.Join(e, sql.ErrNoRows)
			}
			return nil
		})
		if e != nil {
			return 0, nil, e
		}
		for _, f := range files {
			m.forgetFile(f)
		}
		m.broadcast()
		return 204, nil, nil
	})
}

// ---------------------------------------------------------------- admin

func (m *Module) adminTranscodes(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	q, e := query(r, "state", "limit", "cursor")
	if e != nil {
		return e
	}
	state := q.Get("state")
	switch state {
	case "", "queued", "running", "done", "failed", "cancelled":
	default:
		return audiocore.ErrInvalid
	}
	limit, offset := 50, 0
	if s := q.Get("limit"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 1 || n > 100 {
			return audiocore.ErrInvalid
		}
		limit = n
	}
	if s := q.Get("cursor"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 0 || n > 1_000_000 {
			return audiocore.ErrInvalid
		}
		offset = n
	}
	audiocore.JSON(w, 200, m.svc.AdminView(state, offset, limit))
	return nil
}

// AdminDownload is the contract's AdminDownload.
type AdminDownload struct {
	ID             string    `json:"id"`
	AccountID      string    `json:"account_id"`
	DeviceID       string    `json:"device_id"`
	Kind           string    `json:"kind"`
	ItemID         string    `json:"item_id"`
	Profile        string    `json:"profile"`
	State          string    `json:"state"`
	FilesTotal     int       `json:"files_total"`
	FilesReady     int       `json:"files_ready"`
	ConfirmedFiles int       `json:"confirmed_files"`
	Bytes          *int64    `json:"bytes"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (m *Module) adminDownloads(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	q, e := query(r, "limit", "cursor", "account", "device", "state")
	if e != nil {
		return e
	}
	pg, e := parsePage(q)
	if e != nil {
		return e
	}
	where := "SELECT d.id,d.created_ns FROM audio_downloads d WHERE NOT EXISTS(SELECT 1 FROM download_files f WHERE f.download_id=d.id AND NOT (" + p.VisibleSQL("f.library_id", "f.title_id") + "))"
	args := p.VisibleArgs()
	for _, f := range []struct{ param, col string }{{"account", "d.account"}, {"device", "d.device"}, {"state", "d.state"}} {
		if s := q.Get(f.param); s != "" {
			if !idPattern.MatchString(s) || f.param == "state" && !states[s] {
				return audiocore.ErrInvalid
			}
			where += " AND " + f.col + "=?"
			args = append(args, s)
		}
	}
	where, args = pg.where(where, args)
	ds, next, e := m.page(r.Context(), where, args, pg.limit, func(id string) (Download, error) { return m.read(r.Context(), id, true) })
	if e != nil {
		return e
	}
	out := []AdminDownload{}
	for _, d := range ds {
		a := AdminDownload{ID: d.ID, AccountID: d.account, DeviceID: d.DeviceID, Kind: d.Kind, ItemID: d.ItemID, Profile: d.Profile, State: d.State,
			FilesTotal: d.FilesTotal, FilesReady: d.FilesReady, Bytes: d.Bytes, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt}
		for _, f := range d.Files {
			if f.ConfirmedAt != nil {
				a.ConfirmedFiles++
			}
		}
		out = append(out, a)
	}
	audiocore.JSON(w, 200, map[string]any{"downloads": out, "next_cursor": next})
	return nil
}

// Transcoding implements audiocore.TranscodeReporter.
func (m *Module) Transcoding() (audiocore.Transcoding, bool) { return m.svc.Capabilities() }

// DeviceHoldings implements audiocore.HoldingsReporter: per device, its download
// records and the files and bytes it confirmed storing.
func (m *Module) DeviceHoldings(ctx context.Context, devices []string) (map[string]audiocore.DeviceHoldings, error) {
	out := map[string]audiocore.DeviceHoldings{}
	rows, e := m.app.Read().QueryContext(ctx, `SELECT d.device,count(DISTINCT d.id),count(f.confirmed_ns) FILTER (WHERE f.confirmed_ns!=0),
 coalesce(sum(f.bytes) FILTER (WHERE f.confirmed_ns!=0),0) FROM audio_downloads d LEFT JOIN download_files f ON f.download_id=d.id GROUP BY d.device`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, d := range devices {
		want[d] = true
	}
	for rows.Next() {
		var dev string
		var h audiocore.DeviceHoldings
		if e := rows.Scan(&dev, &h.Downloads, &h.ConfirmedFiles, &h.ConfirmedBytes); e != nil {
			return nil, e
		}
		if want[dev] {
			out[dev] = h
		}
	}
	return out, rows.Err()
}
