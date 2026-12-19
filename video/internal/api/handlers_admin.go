package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	coreaccess "github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

const workerHealthTimeout = 2 * time.Second

// AdminGetStatus reports health and counts. A worker that cannot be
// reached is reported in the body, not as an error.
func (s *Server) AdminGetStatus(ctx context.Context, _ apigen.AdminGetStatusRequestObject) (apigen.AdminGetStatusResponseObject, error) {
	users, err := s.d.Auth.CountUsers(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.d.Library.Counts(ctx)
	if err != nil {
		return nil, err
	}
	// Queued and running scans are among the newest; one page of the
	// newest scans is enough to find them.
	recent, err := s.d.Library.ListScans(ctx, "", library.Page{Limit: maxLimit})
	if err != nil {
		return nil, err
	}
	running := []apigen.Scan{}
	for _, sc := range recent.Scans {
		if sc.State == scanfw.Queued || sc.State == scanfw.Running {
			running = append(running, toScan(sc, nil))
		}
	}
	ws := apigen.WorkerStatus{}
	hctx, cancel := context.WithTimeout(ctx, workerHealthTimeout)
	h, herr := s.d.Worker.Health(hctx)
	cancel()
	if herr != nil {
		msg := "worker unreachable"
		if errors.Is(herr, context.DeadlineExceeded) {
			msg = "worker did not answer within 2s"
		}
		ws.Error = &msg
		s.log.WarnContext(ctx, "api: worker health check failed", "error", herr)
	} else {
		ws.Reachable = true
		ws.FfmpegVersion = optStr(h.FFmpegVersion)
	}
	return apigen.AdminGetStatus200JSONResponse{
		Version: s.d.Version, UptimeMs: s.now().Sub(s.started).Milliseconds(), SchemaVersion: int32(s.d.SchemaVersion),
		Worker: ws, RunningScans: running,
		Counts:    apigen.ServerCounts{Users: users, Libraries: c.Libraries, Files: c.Files, Items: toItemCounts(c.ItemsByKind)},
		Downloads: s.downloadStatus(ctx),
	}, nil
}

// ---------------------------------------------------------------- users

func (s *Server) adminUser(ctx context.Context, u auth.User) (apigen.AdminUser, error) {
	libs, err := s.d.Auth.ListLibraryAccess(ctx, u.ID)
	if err != nil {
		return apigen.AdminUser{}, err
	}
	ids, err := s.d.Auth.ListIdentities(ctx, u.ID)
	if err != nil {
		return apigen.AdminUser{}, err
	}
	return toAdminUser(u, libs, ids), nil
}

func (s *Server) adminUserByID(ctx context.Context, id string) (apigen.AdminUser, error) {
	u, err := s.d.Auth.GetUser(ctx, id)
	if err != nil {
		return apigen.AdminUser{}, err
	}
	return s.adminUser(ctx, u)
}

// AdminListUsers lists every user by display name.
func (s *Server) AdminListUsers(ctx context.Context, req apigen.AdminListUsersRequestObject) (apigen.AdminListUsersResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	users, next, err := s.d.Auth.ListUsers(ctx, pg.Cursor, pg.Limit)
	if errors.Is(err, auth.ErrInvalid) {
		return nil, errBadCurs
	}
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListUsers200JSONResponse{Items: make([]apigen.AdminUser, len(users)), NextCursor: optStr(next)}
	for i, u := range users {
		if out.Items[i], err = s.adminUser(ctx, u); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AdminCreateUser creates a user, optionally pre-linked and with grants.
func (s *Server) AdminCreateUser(ctx context.Context, req apigen.AdminCreateUserRequestObject) (apigen.AdminCreateUserResponseObject, error) {
	b := req.Body
	cp := auth.CreateUserParams{DisplayName: b.DisplayName, Email: deref(b.Email), OIDCSubject: deref(b.OIDCSubject)}
	if b.MayDownload != nil {
		cp.NoDownloads = !*b.MayDownload
	}
	if b.IsAdmin != nil {
		cp.IsAdmin = *b.IsAdmin
	}
	if b.AllLibraries != nil {
		cp.AllLibraries = *b.AllLibraries
	}
	if len(cp.OIDCSubject) > 255 {
		return nil, badRequest("oidc_subject is longer than 255 bytes")
	}
	u, err := s.d.Auth.CreateUser(ctx, cp)
	if err != nil {
		return nil, err
	}
	if b.LibraryIds != nil && len(*b.LibraryIds) > 0 {
		if err := s.d.Auth.SetLibraryAccess(ctx, u.ID, cp.AllLibraries, *b.LibraryIds); err != nil {
			return nil, err
		}
	}
	au, err := s.adminUser(ctx, u)
	if err != nil {
		return nil, err
	}
	return apigen.AdminCreateUser201JSONResponse(au), nil
}

// AdminGetUser returns one user.
func (s *Server) AdminGetUser(ctx context.Context, req apigen.AdminGetUserRequestObject) (apigen.AdminGetUserResponseObject, error) {
	au, err := s.adminUserByID(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminGetUser200JSONResponse(au), nil
}

// AdminUpdateUser applies the fields present.
func (s *Server) AdminUpdateUser(ctx context.Context, req apigen.AdminUpdateUserRequestObject) (apigen.AdminUpdateUserResponseObject, error) {
	b := req.Body
	u, err := s.d.Auth.UpdateUser(ctx, req.UserID, auth.UserPatch{
		DisplayName: b.DisplayName, Email: b.Email, IsAdmin: b.IsAdmin, Disabled: b.Disabled, MayDownload: b.MayDownload,
	})
	if err != nil {
		return nil, err
	}
	if !u.MayDownload {
		// The user's live grants end now; the sweep and every signed
		// request would end them too, this only does it at once and
		// announces it.
		if err := s.d.Playback.RevokeUserDownloads(ctx, u.ID); err != nil {
			s.log.WarnContext(ctx, "api: revoke downloads of a user who may no longer download", "user_id", u.ID, "error", err)
		}
	}
	s.core.ForgetAdminCache()
	au, err := s.adminUser(ctx, u)
	if err != nil {
		return nil, err
	}
	return apigen.AdminUpdateUser200JSONResponse(au), nil
}

// AdminDeleteUser deletes a user.
func (s *Server) AdminDeleteUser(ctx context.Context, req apigen.AdminDeleteUserRequestObject) (apigen.AdminDeleteUserResponseObject, error) {
	if err := s.d.Auth.DeleteUser(ctx, req.UserID); err != nil {
		return nil, err
	}
	s.core.ForgetAdminCache()
	return apigen.AdminDeleteUser204Response{}, nil
}

// AdminSetUserLibraries replaces a user's library access.
func (s *Server) AdminSetUserLibraries(ctx context.Context, req apigen.AdminSetUserLibrariesRequestObject) (apigen.AdminSetUserLibrariesResponseObject, error) {
	if len(req.Body.LibraryIds) > 1000 {
		return nil, badRequest("too many library ids")
	}
	if err := s.d.Auth.SetLibraryAccess(ctx, req.UserID, req.Body.AllLibraries, req.Body.LibraryIds); err != nil {
		return nil, err
	}
	au, err := s.adminUserByID(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminSetUserLibraries200JSONResponse(au), nil
}

// AdminListUserDevices lists any user's devices.
func (s *Server) AdminListUserDevices(ctx context.Context, req apigen.AdminListUserDevicesRequestObject) (apigen.AdminListUserDevicesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.d.Auth.GetUser(ctx, req.UserID); err != nil {
		return nil, err
	}
	out, err := s.devicePage(ctx, req.UserID, p.DeviceID, req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	return apigen.AdminListUserDevices200JSONResponse(out), nil
}

// AdminDeleteDevice removes any user's device.
func (s *Server) AdminDeleteDevice(ctx context.Context, req apigen.AdminDeleteDeviceRequestObject) (apigen.AdminDeleteDeviceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.RevokeDevice(ctx, p, req.DeviceID); err != nil {
		return nil, err
	}
	return apigen.AdminDeleteDevice204Response{}, nil
}

// ---------------------------------------------------------------- libraries

// AdminListLibraries lists every library regardless of the admin's access.
func (s *Server) AdminListLibraries(ctx context.Context, req apigen.AdminListLibrariesRequestObject) (apigen.AdminListLibrariesResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	libs, err := s.d.Library.ListLibraries(ctx, library.SystemAccess)
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("admin-libraries", libs, func(l library.Library) string { return l.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListLibraries200JSONResponse{Items: make([]apigen.AdminLibrary, len(items)), NextCursor: next}
	for i, l := range items {
		out.Items[i] = toAdminLibrary(l)
	}
	return out, nil
}

// checkFolders rejects folders on roots that are not configured (the store
// knows nothing about the configuration) and folders that are not usable
// directories inside their root. The check goes through os.Root, so a path
// that leaves the root, directly or through a symlink, fails like a missing
// one. Messages name the folder as root:path, never the host path.
func (s *Server) checkFolders(in []apigen.LibraryFolderInput) error {
	if len(in) > 100 {
		return badRequest("too many folders")
	}
	roots := map[string]*os.Root{}
	defer func() {
		for _, r := range roots {
			r.Close()
		}
	}()
	for _, f := range in {
		idx := slices.IndexFunc(s.d.Roots, func(r config.Root) bool { return r.Name == f.Root })
		if idx < 0 {
			return badRequest("unknown media root " + quoteShort(f.Root))
		}
		root, ok := roots[f.Root]
		if !ok {
			var err error
			if root, err = os.OpenRoot(s.d.Roots[idx].Path); err != nil {
				return badRequest("media root " + quoteShort(f.Root) + " cannot be opened")
			}
			roots[f.Root] = root
		}
		p := f.Path
		if p == "" {
			p = "."
		}
		name := "folder " + quoteShort(f.Root+":"+f.Path)
		st, err := root.Stat(p)
		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
			return badRequest(name + " does not exist in the media root")
		case err != nil:
			return badRequest(name + " is not a directory inside the media root")
		case !st.IsDir():
			return badRequest(name + " is not a directory")
		}
	}
	return nil
}

func quoteShort(s string) string {
	if len(s) > 40 {
		s = s[:40] + "…"
	}
	return `"` + strings.ToValidUTF8(s, "?") + `"`
}

// AdminCreateLibrary creates a library through core/access, the one
// create path (audited, keyed, the access revision moved on), attaching
// its folders in that transaction. The media roots are read before it
// starts: no file I/O while the writer gate is held.
func (s *Server) AdminCreateLibrary(ctx context.Context, req apigen.AdminCreateLibraryRequestObject) (apigen.AdminCreateLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if !b.Kind.Valid() {
		return nil, badRequest("kind must be movies, shows or youtube")
	}
	if len(b.Folders) == 0 {
		return nil, badRequest("a library needs at least one folder")
	}
	if err := s.checkFolders(b.Folders); err != nil {
		return nil, err
	}
	in := coreaccess.LibraryInput{
		Name: b.Name, Kind: string(b.Kind),
		Step: func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
			if err := s.d.Library.CreateLibraryIn(ctx, tx, id, fromFolders(b.Folders)); err != nil {
				return nil, err
			}
			return func(context.Context) { s.d.Library.LibrariesChanged() }, nil
		},
	}
	if b.OwnerID != nil {
		in.OwnerID = *b.OwnerID
	}
	l, err := s.d.Access.CreateLibrary(ctx, actorOf(p), in)
	if errors.Is(err, coreaccess.ErrKeyObject) {
		// The library exists; a start-up sync stores the key's object.
		s.log.WarnContext(ctx, "api: store library key object", "library_id", l.ID, "err", err)
		err = nil
	}
	if err != nil {
		return nil, fromAccess(err)
	}
	lib, err := s.d.Library.GetLibrary(ctx, library.SystemAccess, l.ID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminCreateLibrary201JSONResponse(toAdminLibrary(lib)), nil
}

// AdminGetLibrary returns one library with its folders.
func (s *Server) AdminGetLibrary(ctx context.Context, req apigen.AdminGetLibraryRequestObject) (apigen.AdminGetLibraryResponseObject, error) {
	l, err := s.d.Library.GetLibrary(ctx, library.SystemAccess, req.LibraryID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminGetLibrary200JSONResponse(toAdminLibrary(l)), nil
}

// AdminUpdateLibrary renames a library or replaces its folders, through
// core/access's update (a rename is audited and moves the access revision
// on), the folder change in the same transaction.
func (s *Server) AdminUpdateLibrary(ctx context.Context, req apigen.AdminUpdateLibraryRequestObject) (apigen.AdminUpdateLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	patch := coreaccess.LibraryPatch{Name: req.Body.Name}
	if req.Body.Folders != nil {
		if len(*req.Body.Folders) == 0 {
			return nil, badRequest("a library needs at least one folder")
		}
		if err := s.checkFolders(*req.Body.Folders); err != nil {
			return nil, err
		}
		folders := fromFolders(*req.Body.Folders)
		patch.Step = func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
			removed, err := s.d.Library.ReplaceFoldersIn(ctx, tx, id, folders)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context) {
				s.removeArtwork(ctx, removed)
				s.d.Library.LibrariesChanged()
			}, nil
		}
	}
	if _, err := s.d.Access.UpdateLibrary(ctx, actorOf(p), req.LibraryID, patch); err != nil {
		return nil, fromAccess(err)
	}
	l, err := s.d.Library.GetLibrary(ctx, library.SystemAccess, req.LibraryID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminUpdateLibrary200JSONResponse(toAdminLibrary(l)), nil
}

// AdminDeleteLibrary deletes a library through core/access, the one
// delete path (audited, the access revision moved on); the deleter New
// registered removes the catalog and then the artwork files.
func (s *Server) AdminDeleteLibrary(ctx context.Context, req apigen.AdminDeleteLibraryRequestObject) (apigen.AdminDeleteLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Access.DeleteLibrary(ctx, actorOf(p), req.LibraryID); err != nil {
		return nil, fromAccess(err)
	}
	return apigen.AdminDeleteLibrary204Response{}, nil
}

func actorOf(p auth.Principal) coreaccess.Actor {
	return coreaccess.Actor{UserID: p.UserID, IsAdmin: p.IsAdmin}
}

// fromAccess turns core/access's refusals into the video API's own. Its
// name clash is within one owner's libraries, so the answer tells an
// admin nothing about anyone else's.
func fromAccess(err error) error {
	switch {
	case errors.Is(err, coreaccess.ErrNotFound):
		return library.ErrNotFound
	case errors.Is(err, coreaccess.ErrNameTaken):
		return fmt.Errorf("%w: the owner already has a library of that name", library.ErrConflict)
	case errors.Is(err, coreaccess.ErrInvalid):
		// Its messages name the field, never a value.
		return &library.InvalidError{Msg: strings.TrimPrefix(strings.TrimPrefix(err.Error(), coreaccess.ErrInvalid.Error()), ": ")}
	case errors.Is(err, coreaccess.ErrForbidden), errors.Is(err, coreaccess.ErrNotOwner):
		return &httpapi.Error{Status: http.StatusForbidden, Code: httpapi.CodeForbidden}
	}
	return err
}

// deleteLibraryIn removes a video library's catalog in the core API's
// delete transaction; its artwork files go once that has committed.
func (s *Server) deleteLibraryIn(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
	removed, err := s.d.Library.DeleteLibraryIn(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) {
		s.removeArtwork(ctx, removed)
		s.d.Library.LibrariesChanged()
	}, nil
}

// removeArtwork deletes the files of artwork rows that are gone. Failures
// only leave orphan files, so they are logged, not returned.
func (s *Server) removeArtwork(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	root, err := os.OpenRoot(s.d.DataDir)
	if err != nil {
		s.log.WarnContext(ctx, "api: open data dir to remove artwork", "error", logging.Pathless(err))
		return
	}
	defer root.Close()
	for _, id := range ids {
		for _, size := range []string{"small", "medium", "large"} {
			rel, ok := scan.ArtworkRelPath(id, size)
			if !ok {
				continue
			}
			if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
				s.log.WarnContext(ctx, "api: remove artwork file", "artwork_id", id, "error", logging.Pathless(err))
			}
		}
	}
}

// AdminListMediaRoots lists the configured roots by name.
func (s *Server) AdminListMediaRoots(_ context.Context, req apigen.AdminListMediaRootsRequestObject) (apigen.AdminListMediaRootsResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(s.d.Roots))
	for i, r := range s.d.Roots {
		names[i] = r.Name
	}
	slices.Sort(names)
	items, next, err := pageSlice("media-roots", names, func(n string) string { return n }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListMediaRoots200JSONResponse{Items: make([]apigen.MediaRoot, len(items)), NextCursor: next}
	for i, n := range items {
		out.Items[i] = apigen.MediaRoot{Name: n}
	}
	return out, nil
}

const (
	maxDirScan    = 20000 // entries read from one directory
	maxDirEntries = 2000  // directories returned from one directory
)

// junkDirs are names NAS boxes and operating systems leave in media trees.
var junkDirs = map[string]bool{
	"@eadir": true, "#recycle": true, "#snapshot": true, "$recycle.bin": true,
	"system volume information": true, "lost+found": true, "@recycle": true,
}

// cleanRelDir validates a directory path relative to a root: "." or a
// clean, local, forward-slash path.
func cleanRelDir(p string) (string, error) {
	if p == "" || p == "." {
		return ".", nil
	}
	if len(p) > 4096 || strings.ContainsRune(p, 0) || strings.Contains(p, `\`) ||
		path.Clean(p) != p || !filepath.IsLocal(p) || strings.HasPrefix(p, "/") {
		return "", badRequest("path must be a clean relative path inside the root")
	}
	return p, nil
}

// AdminListMediaRootDirectories lists subdirectories for choosing library
// folders: names only, directories only, through os.Root.
func (s *Server) AdminListMediaRootDirectories(_ context.Context, req apigen.AdminListMediaRootDirectoriesRequestObject) (apigen.AdminListMediaRootDirectoriesResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	idx := slices.IndexFunc(s.d.Roots, func(r config.Root) bool { return r.Name == req.Root })
	if idx < 0 {
		return nil, errNotFound
	}
	rel, err := cleanRelDir(deref(req.Params.Path))
	if err != nil {
		return nil, err
	}
	names, err := listDirs(s.d.Roots[idx].Path, rel)
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("dirs:"+req.Root+":"+rel, names, func(n string) string { return n }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListMediaRootDirectories200JSONResponse{Items: make([]apigen.Directory, len(items)), NextCursor: next}
	for i, n := range items {
		out.Items[i] = apigen.Directory{Name: n, Path: path.Join(rel, n)}
	}
	return out, nil
}

func listDirs(rootPath, rel string) ([]string, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err // a configured root that is gone is the operator's problem
	}
	defer root.Close()
	d, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return nil, errNotFound
		}
		return nil, badRequest("path cannot be opened inside the root")
	}
	defer d.Close()
	if st, err := d.Stat(); err != nil || !st.IsDir() {
		return nil, errNotFound
	}
	var names []string
	read := 0
	for read < maxDirScan {
		ents, err := d.ReadDir(500)
		read += len(ents)
		for _, e := range ents {
			n := e.Name()
			// Symlinks are skipped: a library folder must be a real directory.
			if !e.IsDir() || strings.HasPrefix(n, ".") || junkDirs[strings.ToLower(n)] || !validName(n) {
				continue
			}
			names = append(names, n)
		}
		if err == io.EOF || len(ents) == 0 {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(names)
	if len(names) > maxDirEntries {
		names = names[:maxDirEntries]
	}
	return names, nil
}

// validName drops names that could not round-trip as a library folder path.
func validName(n string) bool {
	return n != "" && !strings.ContainsAny(n, "\\\x00") && strings.ToValidUTF8(n, "") == n
}

// ---------------------------------------------------------------- scans

// entryCounts counts a scan's report by severity.
func (s *Server) entryCounts(ctx context.Context, scanID string) (*apigen.ScanEntryCounts, error) {
	var c apigen.ScanEntryCounts
	for _, sev := range []string{"info", "warning", "error"} {
		n, cursor := int64(0), ""
		for range 500 { // at most 100,000 entries per severity
			pg, err := s.d.Library.ListScanEntries(ctx, scanID, sev, library.Page{Cursor: cursor, Limit: maxLimit})
			if err != nil {
				return nil, err
			}
			n += int64(len(pg.Entries))
			if cursor = pg.NextCursor; cursor == "" {
				break
			}
		}
		switch sev {
		case "info":
			c.Info = n
		case "warning":
			c.Warning = n
		default:
			c.Error = n
		}
	}
	return &c, nil
}

func (s *Server) scanWithCounts(ctx context.Context, id string) (apigen.Scan, error) {
	sc, err := s.d.Library.GetScan(ctx, id)
	if err != nil {
		return apigen.Scan{}, err
	}
	c, err := s.entryCounts(ctx, id)
	if err != nil {
		return apigen.Scan{}, err
	}
	return toScan(sc, c), nil
}

// AdminStartScan queues a scan, forced if the optional body says so.
func (s *Server) AdminStartScan(ctx context.Context, req apigen.AdminStartScanRequestObject) (apigen.AdminStartScanResponseObject, error) {
	var opts scanfw.StartOptions
	if req.Body != nil && req.Body.Force != nil {
		opts.Force = *req.Body.Force
	}
	sc, err := s.d.Scans.StartWith(ctx, req.LibraryID, opts)
	if err != nil {
		return nil, err
	}
	return apigen.AdminStartScan202JSONResponse(toScan(sc, &apigen.ScanEntryCounts{})), nil
}

// AdminListScans lists scans newest first.
func (s *Server) AdminListScans(ctx context.Context, req apigen.AdminListScansRequestObject) (apigen.AdminListScansResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.ListScans(ctx, deref(req.Params.LibraryID), pg)
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListScans200JSONResponse{Items: make([]apigen.Scan, len(res.Scans)), NextCursor: optStr(res.NextCursor)}
	for i, sc := range res.Scans {
		out.Items[i] = toScan(sc, nil)
	}
	return out, nil
}

// AdminGetScan returns one scan with its report counts.
func (s *Server) AdminGetScan(ctx context.Context, req apigen.AdminGetScanRequestObject) (apigen.AdminGetScanResponseObject, error) {
	sc, err := s.scanWithCounts(ctx, req.ScanID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminGetScan200JSONResponse(sc), nil
}

// AdminListScanEntries pages through a scan report.
func (s *Server) AdminListScanEntries(ctx context.Context, req apigen.AdminListScanEntriesRequestObject) (apigen.AdminListScanEntriesResponseObject, error) {
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	sev := ""
	if req.Params.Severity != nil {
		if !req.Params.Severity.Valid() {
			return nil, badRequest("severity must be info, warning or error")
		}
		sev = string(*req.Params.Severity)
	}
	res, err := s.d.Library.ListScanEntries(ctx, req.ScanID, sev, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.AdminListScanEntries200JSONResponse{Items: make([]apigen.ScanEntry, len(res.Entries)), NextCursor: optStr(res.NextCursor)}
	for i, e := range res.Entries {
		out.Items[i] = toScanEntry(e)
	}
	return out, nil
}

// AdminCancelScan asks a scan to stop.
func (s *Server) AdminCancelScan(ctx context.Context, req apigen.AdminCancelScanRequestObject) (apigen.AdminCancelScanResponseObject, error) {
	if _, err := s.d.Library.GetScan(ctx, req.ScanID); err != nil {
		return nil, err
	}
	if err := s.d.Scans.Cancel(ctx, req.ScanID); err != nil {
		return nil, err
	}
	sc, err := s.scanWithCounts(ctx, req.ScanID)
	if err != nil {
		return nil, err
	}
	return apigen.AdminCancelScan200JSONResponse(sc), nil
}

// ---------------------------------------------------------------- search

// AdminListSearchIndexes reports the running search index, if any.
func (s *Server) AdminListSearchIndexes(_ context.Context, _ apigen.AdminListSearchIndexesRequestObject) (apigen.AdminListSearchIndexesResponseObject, error) {
	out := apigen.AdminListSearchIndexes200JSONResponse{Indexes: []apigen.SearchIndexStatus{}}
	if x := s.d.Library.SearchIndex(); x != nil {
		out.Indexes = append(out.Indexes, toSearchIndexStatus(library.SearchIndexName, x.Feeder().Status()))
	}
	return out, nil
}

// AdminRebuildSearchIndex asks for a rebuild and returns at once; searches
// keep answering from the current content until the new build replaces it.
func (s *Server) AdminRebuildSearchIndex(ctx context.Context, req apigen.AdminRebuildSearchIndexRequestObject) (apigen.AdminRebuildSearchIndexResponseObject, error) {
	x := s.d.Library.SearchIndex()
	if req.Index != library.SearchIndexName || x == nil {
		return nil, errNotFound
	}
	x.Feeder().Rebuild()
	s.log.InfoContext(ctx, "api: search index rebuild requested", "index", req.Index)
	return apigen.AdminRebuildSearchIndex202JSONResponse(toSearchIndexStatus(req.Index, x.Feeder().Status())), nil
}
