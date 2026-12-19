package audiobook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

type knownTrack struct {
	id, book, path, digest string
	size, mtime            int64
	available              bool
}

// Import applies the library's published manifest. A rejected manifest keeps
// the previous catalog; large removals need an offline approval of its digest.
func (m *Module) Import(ctx context.Context, lib string) error {
	return m.app.TrackScan(lib, func(status *string) error { return m.importManifest(ctx, lib, status) })
}
func (m *Module) importManifest(ctx context.Context, lib string, status *string) error {
	a := m.app
	rootPath := a.LibraryRoot(lib, audiocore.KindAudiobook)
	if rootPath == "" {
		return errors.New("unknown library")
	}
	exchange, e := os.OpenRoot(a.C.ExchangeDir)
	if e != nil {
		return e
	}
	defer exchange.Close()
	f, e := catalog.OpenRegular(exchange, lib+".json")
	if e != nil {
		return e
	}
	b, e := io.ReadAll(io.LimitReader(f, catalog.MaxManifestBytes+1))
	f.Close()
	if e != nil {
		return e
	}
	mf, e := catalog.Decode(bytes.NewReader(b))
	if e != nil || !mf.Complete || mf.LibraryID != lib || (mf.MediaKind != "" && mf.MediaKind != audiocore.KindAudiobook) {
		return errors.New("incomplete or invalid manifest")
	}
	sum := sha256.Sum256(b)
	manifestDigest := hex.EncodeToString(sum[:])
	var previous int64
	var lastDigest string
	e = a.Read().QueryRowContext(ctx, "SELECT generation,digest FROM audio_scans WHERE library_id=?", lib).Scan(&previous, &lastDigest)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if mf.Generation == previous && manifestDigest == lastDigest {
		return nil
	}
	if mf.Generation <= previous {
		return errors.New("nonmonotonic manifest")
	}
	root, e := os.OpenRoot(rootPath)
	if e != nil {
		return e
	}
	defer root.Close()
	*status = "media_mount_or_content_mismatch"
	if e = catalog.CheckSentinel(root, a.Folders()[lib].Marker); e != nil {
		return e
	}
	rows, e := a.Read().QueryContext(ctx, `SELECT t.id,t.book_id,t.path,t.digest,t.size,t.mtime_ns,t.available
 FROM tracks t JOIN books b ON b.id=t.book_id WHERE b.library_id=? ORDER BY t.available DESC,t.id`, lib)
	if e != nil {
		return e
	}
	byPath := map[string]knownTrack{}
	byDigest := map[string][]knownTrack{}
	active := map[string]knownTrack{}
	for rows.Next() {
		var k knownTrack
		if e = rows.Scan(&k.id, &k.book, &k.path, &k.digest, &k.size, &k.mtime, &k.available); e != nil {
			rows.Close()
			return e
		}
		if _, ok := byPath[k.path]; !ok {
			byPath[k.path] = k
		}
		if k.available {
			byDigest[k.digest] = append(byDigest[k.digest], k)
			active[k.id] = k
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	incomingDigest := map[string]int{}
	seenPath := map[string]bool{}
	priorError := map[string]bool{}
	for _, x := range mf.Errors {
		if x.Code == "invalid_path" || x.Code == "special_file" {
			continue // no longer a readable file: not kept
		}
		seenPath[x.Path] = true
		priorError[x.Path] = true
		if x.Code == catalog.UnreadableDirectory {
			// A folder the scanner could not list: every track known under
			// it keeps its record, so it never counts as removed.
			for p := range byPath {
				if catalog.UnderDirectory(p, x.Path) {
					seenPath[p], priorError[p] = true, true
				}
			}
		}
	}
	for _, book := range mf.Books {
		for _, t := range book.Tracks {
			seenPath[t.Path] = true
			incomingDigest[t.Digest]++
			k, ok := byPath[t.Path]
			if !ok || k.digest != t.Digest || k.size != t.Size || k.mtime != t.MTimeNS || !k.available {
				x, e := a.OpenVerified(ctx, root, t.Path, t.Digest, t.Size, t.MTimeNS)
				if e != nil {
					return e
				}
				x.Close()
			} else {
				f, e := catalog.OpenRegular(root, t.Path)
				if e != nil {
					return e
				}
				st, e := f.Stat()
				f.Close()
				if e != nil || st.Size() != t.Size || st.ModTime().UnixNano() != t.MTimeNS {
					return errors.New("indexed attributes mismatch")
				}
			}
		}
	}
	if e = catalog.CheckSentinel(root, a.Folders()[lib].Marker); e != nil {
		return e
	}
	type planTrack struct {
		id string
		t  catalog.Track
	}
	type planBook struct {
		id string
		b  catalog.Book
		ts []planTrack
	}
	var plan []planBook
	keep := map[string]bool{}
	usedBooks := map[string]bool{}
	for _, b := range mf.Books {
		p := planBook{b: b}
		found := map[string]bool{}
		for _, t := range b.Tracks {
			pTrack := planTrack{t: t}
			if k, ok := byPath[t.Path]; ok {
				found[k.book] = true
				if k.digest == t.Digest {
					pTrack.id = k.id
				}
			} else if old := byDigest[t.Digest]; len(old) == 1 && incomingDigest[t.Digest] == 1 && !seenPath[old[0].path] {
				found[old[0].book] = true
				pTrack.id = old[0].id
			}
			if pTrack.id == "" {
				pTrack.id = audiocore.NewID()
			}
			if keep[pTrack.id] {
				return errors.New("ambiguous track identity")
			}
			keep[pTrack.id] = true
			p.ts = append(p.ts, pTrack)
		}
		if len(found) > 1 {
			return errors.New("ambiguous book regroup; catalog retained")
		}
		for k := range found {
			p.id = k
		}
		if p.id == "" {
			p.id = audiocore.NewID()
		}
		if usedBooks[p.id] {
			return errors.New("ambiguous book split; catalog retained")
		}
		usedBooks[p.id] = true
		plan = append(plan, p)
	}
	// An overflowing manifest leaves files out: nothing it omits is removed.
	overflow := mf.Overflow > 0
	removed := 0
	for id, k := range active {
		if !keep[id] && !seenPath[k.path] && !overflow {
			removed++
		}
	}
	*status = "manifest_requires_removal_approval"
	needsApproval := removed > 0 && (removed == len(active) || (removed >= 3 && removed*5 >= len(active)))
	if needsApproval {
		var granted string
		if e = a.Read().QueryRowContext(ctx, "SELECT digest FROM removal_approvals WHERE library_id=?", lib).Scan(&granted); e != nil || granted != manifestDigest {
			return errors.New("offline approval required for manifest digest " + manifestDigest)
		}
	}
	covers := m.storeArtwork(ctx, root, mf)
	*status = "catalog_database_write_failed"
	now := time.Now().UnixNano()
	return a.Write(ctx, func(tx *sql.Tx) error {
		if e := a.VerifyLibrary(ctx, tx, lib, audiocore.KindAudiobook); e != nil {
			return e
		}
		if e := catalog.CheckSentinel(root, a.Folders()[lib].Marker); e != nil {
			return e
		}
		before, e := bookPrints(ctx, tx, lib)
		if e != nil {
			return e
		}
		for tid, k := range active {
			if !keep[tid] && !priorError[k.path] && !overflow {
				if _, e = tx.ExecContext(ctx, "UPDATE tracks SET available=0 WHERE id=?", tid); e != nil {
					return e
				}
			}
		}
		for _, p := range plan {
			if _, e = tx.ExecContext(ctx, `INSERT INTO books(id,library_id,title,author,narrator,series,available,artwork,added_ns) VALUES(?,?,?,?,?,?,1,?,?)
     ON CONFLICT(id) DO UPDATE SET title=excluded.title,author=excluded.author,narrator=excluded.narrator,series=excluded.series,available=1,artwork=excluded.artwork`, p.id, lib, p.b.Title, p.b.Author, p.b.Narrator, p.b.Series, covers[p.b.Artwork], now); e != nil {
				return e
			}
			for i, t := range p.ts {
				ch, e := json.Marshal(t.t.Chapters)
				if e != nil {
					return e
				}
				if _, e = tx.ExecContext(ctx, `INSERT INTO tracks(id,book_id,path,digest,size,mtime_ns,duration_ms,codec,ordinal,chapters,available) VALUES(?,?,?,?,?,?,?,?,?,?,1)
    ON CONFLICT(id) DO UPDATE SET path=excluded.path,size=excluded.size,mtime_ns=excluded.mtime_ns,duration_ms=excluded.duration_ms,codec=excluded.codec,ordinal=excluded.ordinal,chapters=excluded.chapters,available=1`, t.id, p.id, t.t.Path, t.t.Digest, t.t.Size, t.t.MTimeNS, t.t.DurationMS, t.t.Codec, i, ch); e != nil {
					return e
				}
			}
		}
		if _, e = tx.ExecContext(ctx, "UPDATE books SET available=CASE WHEN EXISTS(SELECT 1 FROM tracks t WHERE t.book_id=books.id AND t.available=1) THEN 1 ELSE 0 END WHERE library_id=?", lib); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO audio_scans(library_id,generation,digest,accepted_ns,files,errors,media_kind) VALUES(?,?,?,?,?,?,'audiobook') ON CONFLICT(library_id) DO UPDATE SET generation=excluded.generation,digest=excluded.digest,accepted_ns=excluded.accepted_ns,files=excluded.files,errors=excluded.errors,media_kind=excluded.media_kind`, lib, mf.Generation, manifestDigest, time.Now().UnixNano(), len(keep), len(mf.Errors)); e != nil {
			return e
		}
		codes := map[string]int{}
		for _, x := range mf.Errors {
			codes[x.Code]++
		}
		codesJSON, _ := json.Marshal(codes)
		if _, e = tx.ExecContext(ctx, `INSERT INTO book_scans(library_id,overflow,error_codes) VALUES(?,?,?) ON CONFLICT(library_id) DO UPDATE SET overflow=excluded.overflow,error_codes=excluded.error_codes`, lib, mf.Overflow, string(codesJSON)); e != nil {
			return e
		}
		if needsApproval {
			_, e = tx.ExecContext(ctx, "DELETE FROM removal_approvals WHERE library_id=?", lib)
			if e != nil {
				return e
			}
		}
		after, e := bookPrints(ctx, tx, lib)
		if e != nil {
			return e
		}
		// Books are never deleted, and a change of anything the index holds
		// (title, author, narrator, series, availability) changes a print,
		// so the search changes recorded here are all there are.
		for id, fp := range after {
			if before[id] != fp {
				if e = m.log.LogChange(ctx, tx, lib, id, "", "book", id); e != nil {
					return e
				}
				if e = searchChanged(ctx, tx, id); e != nil {
					return e
				}
			}
		}
		return m.log.Prune(ctx, tx)
	})
}

// bookPrints fingerprints every book of lib as clients see it (metadata,
// availability, cover and its tracks), to log the books an import changed.
func bookPrints(ctx context.Context, tx *sql.Tx, lib string) (map[string]string, error) {
	rows, e := tx.QueryContext(ctx, `SELECT b.id,b.title,b.author,b.narrator,b.series,b.available,b.artwork,
 coalesce((SELECT group_concat(t.id||':'||t.digest||':'||t.duration_ms||':'||t.ordinal||':'||t.available||':'||t.codec||':'||hex(t.chapters),',') FROM (SELECT * FROM tracks WHERE book_id=b.id ORDER BY ordinal,id) t),'')
 FROM books b WHERE b.library_id=?`, lib)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, title, author, narrator, series, art, tracks string
		var avail bool
		if e = rows.Scan(&id, &title, &author, &narrator, &series, &avail, &art, &tracks); e != nil {
			return nil, e
		}
		h := sha256.New()
		for _, v := range []string{title, author, narrator, series, strconv.FormatBool(avail), art, tracks} {
			h.Write([]byte(v))
			h.Write([]byte{0})
		}
		out[id] = hex.EncodeToString(h.Sum(nil))
	}
	return out, rows.Err()
}

// storeArtwork caches renditions of every book cover the manifest names and
// returns the covers now servable (hash -> hash). The source is verified again
// (the embedded picture's track, or the folder image) and the picture is
// extracted and resized by the confined ffmpeg. Failures only leave a book
// without a cover; they never fail an import.
func (m *Module) storeArtwork(ctx context.Context, root *os.Root, mf catalog.Manifest) map[string]string {
	used := map[string]bool{}
	for _, b := range mf.Books {
		if b.Artwork != "" {
			used[b.Artwork] = true
		}
	}
	size := map[string]int64{}
	for _, b := range mf.Books {
		for _, t := range b.Tracks {
			size[t.Path] = t.Size
		}
	}
	ffmpeg := m.app.C.FFmpegPath()
	out := map[string]string{}
	for _, art := range mf.Artwork {
		if !used[art.Hash] {
			continue
		}
		if m.app.HasArtwork(art.Hash) {
			out[art.Hash] = art.Hash
			continue
		}
		n := art.Size
		if art.Embedded {
			n = size[art.Path]
		}
		f, e := m.app.OpenVerified(ctx, root, art.Path, art.Digest, n, art.MTimeNS)
		if e != nil {
			m.app.Log.Warn("book_artwork_unavailable")
			continue
		}
		var image []byte
		if art.Embedded {
			image, e = catalog.ExtractPicture(ctx, ffmpeg, f)
		} else {
			image, e = io.ReadAll(io.LimitReader(f, catalog.MaxArtworkBytes+1))
		}
		f.Close()
		if e == nil {
			e = m.app.StoreArtwork(ctx, art.Hash, image)
		}
		if e != nil {
			m.app.Log.Warn("book_artwork_failed")
			continue
		}
		out[art.Hash] = art.Hash
	}
	return out
}
