package ctl

import (
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// sub dispatches a nested command such as `admin users list`.
func sub(c *cmdCtx, group string, args []string, cmds map[string]func(*cmdCtx, []string) error) error {
	if len(args) == 0 || cmds[args[0]] == nil {
		var names []string
		for n := range cmds {
			names = append(names, n)
		}
		return usagef("usage: %s {%s}", group, strings.Join(sortedStrings(names), "|"))
	}
	return cmds[args[0]](c, args[1:])
}

func cmdAdmin(c *cmdCtx, args []string) error {
	return sub(c, "admin", args, map[string]func(*cmdCtx, []string) error{
		"status": adminStatus,
		"users":  adminUsers,
		// `admin user create` reads as well as `admin users create`.
		"user":    adminUsers,
		"devices": adminUserDevices,
		"device": func(c *cmdCtx, a []string) error {
			pos, err := parse(c.flags("admin device"), a, 2, 2)
			if err != nil || pos[0] != "revoke" {
				return usagef("usage: admin device revoke ID")
			}
			cl, err := c.client()
			if err != nil {
				return err
			}
			r, err := cl.AdminDeleteDeviceWithResponse(c.ctx, pos[1])
			return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Device removed.") })
		},
		"libraries": func(c *cmdCtx, a []string) error {
			return sub(c, "admin libraries", a, map[string]func(*cmdCtx, []string) error{
				"list": adminLibrariesList, "create": adminLibraryCreate, "update": adminLibraryUpdate,
				"delete": adminLibraryDelete,
			})
		},
		"roots": adminRoots,
		"dirs":  adminDirs,
		"scan": func(c *cmdCtx, a []string) error {
			return sub(c, "admin scan", a, map[string]func(*cmdCtx, []string) error{
				"start": adminScanStart, "list": adminScanList, "get": adminScanGet,
				"entries": adminScanEntries, "cancel": adminScanCancel,
			})
		},
		"search": func(c *cmdCtx, a []string) error {
			return sub(c, "admin search", a, map[string]func(*cmdCtx, []string) error{
				"status": adminSearchStatus, "rebuild": adminSearchRebuild,
			})
		},
	})
}

func adminUsers(c *cmdCtx, a []string) error {
	return sub(c, "admin users", a, map[string]func(*cmdCtx, []string) error{
		"list": adminUsersList, "create": adminUserCreate, "get": adminUserGet,
		"update": adminUserUpdate, "delete": adminUserDelete, "set-libraries": adminUserSetLibraries,
	})
}

func adminStatus(c *cmdCtx, args []string) error {
	_, cl, err := c.start(c.flags("admin status"), args, 0, 0)
	if err != nil {
		return err
	}
	r, err := cl.AdminGetStatusWithResponse(c.ctx)
	return c.emit(r, err, func() {
		s := r.JSON200
		n := s.Counts.Items
		worker := "unreachable " + str(s.Worker.Error)
		if s.Worker.Reachable {
			worker = "ok " + str(s.Worker.Version) + " ffmpeg " + str(s.Worker.FfmpegVersion)
		}
		c.kv("version", s.Version, "uptime", (time.Duration(s.UptimeMs) * time.Millisecond).String(),
			"schema", fmt.Sprint(s.SchemaVersion), "worker", worker,
			"users", fmt.Sprint(s.Counts.Users), "libraries", fmt.Sprint(s.Counts.Libraries), "files", fmt.Sprint(s.Counts.Files),
			"items", fmt.Sprintf("%d movies, %d series, %d seasons, %d episodes, %d channels, %d videos, %d extras",
				n.Movie, n.Series, n.Season, n.Episode, n.Channel, n.Video, n.Extra),
			"running scans", fmt.Sprint(len(s.RunningScans)),
			"downloads", fmt.Sprintf("enabled %t, %d live grants (%d preparing)", s.Downloads.Enabled, s.Downloads.LiveGrants, s.Downloads.PreparingGrants),
			"download encodes", downloadEncodesText(s.Downloads))
	})
}

func (c *cmdCtx) adminUser(u *apigen.AdminUser) {
	var ids []string
	for _, i := range u.Identities {
		ids = append(ids, i.Issuer+" "+i.Subject)
	}
	c.kv("id", u.ID, "name", u.DisplayName, "email", str(u.Email), "admin", fmt.Sprint(u.IsAdmin),
		"disabled", fmt.Sprint(u.Disabled), "may download", fmt.Sprint(u.MayDownload), "all libraries", fmt.Sprint(u.AllLibraries),
		"libraries", strings.Join(u.LibraryIds, ", "), "identities", strings.Join(ids, "; "),
		"created", ms(u.CreatedAt), "updated", ms(u.UpdatedAt))
}

func adminUsersList(c *cmdCtx, args []string) error {
	fs := c.flags("admin users list")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListUsersWithResponse(c.ctx, &apigen.AdminListUsersParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(us []apigen.AdminUser) {
		var rows [][]string
		for _, u := range us {
			rows = append(rows, []string{u.ID, u.DisplayName, str(u.Email), yes(u.IsAdmin, "admin"), yes(u.Disabled, "disabled"), yes(u.AllLibraries, "all")})
		}
		c.table([]string{"ID", "NAME", "EMAIL", "ADMIN", "DISABLED", "LIBRARIES"}, rows)
	})
}

func yes(b bool, s string) string {
	if b {
		return s
	}
	return ""
}

// adminLibraryIDs resolves ID|NAME arguments against every library.
func adminLibraryIDs(c *cmdCtx, cl *apigen.ClientWithResponses, refs []string) ([]string, error) {
	var libs []apigen.AdminLibrary
	list := func() ([]apigen.AdminLibrary, error) {
		if libs != nil {
			return libs, nil
		}
		var err error
		libs, err = collect[apigen.AdminLibrary](func(cur *string) (any, error) {
			return cl.AdminListLibrariesWithResponse(c.ctx, &apigen.AdminListLibrariesParams{Cursor: cur})
		})
		return libs, err
	}
	ids := []string{}
	for _, ref := range refs {
		id, err := resolve("library", ref, list, func(l apigen.AdminLibrary) string { return l.Name }, func(l apigen.AdminLibrary) string { return l.ID },
			func(l apigen.AdminLibrary) string { return l.ID + " owned by " + l.OwnerName })
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func adminUserCreate(c *cmdCtx, args []string) error {
	fs := c.flags("admin users create")
	name := fs.String("name", "", "display name (default: the email address)")
	email := fs.String("email", "", "email address; the user can then sign in with emailed codes")
	admin := fs.Bool("admin", false, "make an admin")
	all := fs.Bool("all-libraries", false, "access to every library")
	subject := fs.String("oidc-subject", "", "pre-link to this OIDC subject")
	noDownloads := fs.Bool("no-downloads", false, "do not let the user create download grants")
	var libs multiFlag
	fs.Var(&libs, "library", "library ID or name (repeatable)")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *name == "" {
		if *email == "" {
			return usagef("admin users create: --name or --email is required")
		}
		*name = strings.TrimSpace(*email)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	req := apigen.CreateUserRequest{DisplayName: *name, IsAdmin: admin, AllLibraries: all}
	if *noDownloads {
		req.MayDownload = ptr(false)
	}
	if *email != "" {
		req.Email = email
	}
	if *subject != "" {
		req.OIDCSubject = subject
	}
	if len(libs) > 0 {
		ids, err := adminLibraryIDs(c, cl, libs)
		if err != nil {
			return err
		}
		req.LibraryIds = &ids
	}
	r, err := cl.AdminCreateUserWithResponse(c.ctx, req)
	return c.emit(r, err, func() { c.adminUser(r.JSON201) })
}

func adminUserGet(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("admin users get"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.AdminGetUserWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { c.adminUser(r.JSON200) })
}

func adminUserUpdate(c *cmdCtx, args []string) error {
	fs := c.flags("admin users update")
	name := fs.String("name", "", "display name")
	email := fs.String("email", "", "email (empty removes)")
	admin := fs.Bool("admin", false, "admin (--admin=false to revoke)")
	disabled := fs.Bool("disabled", false, "disabled (--disabled=false to enable)")
	mayDownload := fs.Bool("may-download", true, "may create download grants (--may-download=false ends the user's grants)")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	var req apigen.UpdateUserRequest
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "name":
			req.DisplayName = name
		case "email":
			req.Email = email
		case "admin":
			req.IsAdmin = admin
		case "disabled":
			req.Disabled = disabled
		case "may-download":
			req.MayDownload = mayDownload
		}
	})
	cl, err := c.client()
	if err != nil {
		return err
	}
	r, err := cl.AdminUpdateUserWithResponse(c.ctx, pos[0], req)
	return c.emit(r, err, func() { c.adminUser(r.JSON200) })
}

func adminUserDelete(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("admin users delete"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.AdminDeleteUserWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "User deleted.") })
}

func adminUserSetLibraries(c *cmdCtx, args []string) error {
	fs := c.flags("admin users set-libraries")
	all := fs.Bool("all", false, "access to every library")
	var libs multiFlag
	fs.Var(&libs, "library", "library ID or name (repeatable)")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	ids, err := adminLibraryIDs(c, cl, libs)
	if err != nil {
		return err
	}
	r, err := cl.AdminSetUserLibrariesWithResponse(c.ctx, pos[0], apigen.UserLibrariesRequest{AllLibraries: *all, LibraryIds: ids})
	return c.emit(r, err, func() { c.adminUser(r.JSON200) })
}

func adminUserDevices(c *cmdCtx, args []string) error {
	fs := c.flags("admin devices")
	pg := pageFlags(fs)
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListUserDevicesWithResponse(c.ctx, pos[0], &apigen.AdminListUserDevicesParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(ds []apigen.Device) {
		cs := make([]coregen.Device, len(ds))
		for i, d := range ds {
			cs[i] = coreDevice(d)
		}
		c.table(deviceHeader, deviceRows(cs))
	})
}

func (c *cmdCtx) adminLibraries(ls []apigen.AdminLibrary) {
	var rows [][]string
	for _, l := range ls {
		var fs []string
		for _, f := range l.Folders {
			fs = append(fs, f.Root+":"+f.Path)
		}
		rows = append(rows, []string{l.ID, l.Name, string(l.Kind), strings.Join(fs, " ")})
	}
	c.table([]string{"ID", "NAME", "KIND", "FOLDERS"}, rows)
}

func adminLibrariesList(c *cmdCtx, args []string) error {
	fs := c.flags("admin libraries list")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListLibrariesWithResponse(c.ctx, &apigen.AdminListLibrariesParams{Cursor: cur, Limit: pg.limitPtr()})
	}, c.adminLibraries)
}

func folderInputs(fs []string) ([]apigen.LibraryFolderInput, error) {
	var out []apigen.LibraryFolderInput
	for _, f := range fs {
		root, path, ok := strings.Cut(f, ":")
		if !ok || root == "" {
			return nil, usagef("--folder must be ROOT:PATH, got %q", f)
		}
		if path == "" {
			path = "."
		}
		out = append(out, apigen.LibraryFolderInput{Root: root, Path: path})
	}
	return out, nil
}

func adminLibraryCreate(c *cmdCtx, args []string) error {
	fs := c.flags("admin libraries create")
	name := fs.String("name", "", "library name (required)")
	kind := fs.String("kind", "", "movies|shows|youtube (required)")
	var folders multiFlag
	fs.Var(&folders, "folder", "ROOT:PATH (repeatable, at least one)")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	k := apigen.LibraryKind(*kind)
	if *name == "" || !k.Valid() || len(folders) == 0 {
		return usagef("usage: admin libraries create --name N --kind movies|shows|youtube --folder ROOT:PATH ...")
	}
	in, err := folderInputs(folders)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	r, err := cl.AdminCreateLibraryWithResponse(c.ctx, apigen.CreateLibraryRequest{Name: *name, Kind: k, Folders: in})
	return c.emit(r, err, func() { c.adminLibraries([]apigen.AdminLibrary{*r.JSON201}) })
}

func adminLibraryUpdate(c *cmdCtx, args []string) error {
	fs := c.flags("admin libraries update")
	name := fs.String("name", "", "new name")
	var folders multiFlag
	fs.Var(&folders, "folder", "ROOT:PATH (repeatable; replaces all folders)")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	ids, err := adminLibraryIDs(c, cl, pos)
	if err != nil {
		return err
	}
	var req apigen.UpdateLibraryRequest
	if *name != "" {
		req.Name = name
	}
	if len(folders) > 0 {
		in, err := folderInputs(folders)
		if err != nil {
			return err
		}
		req.Folders = &in
	}
	r, err := cl.AdminUpdateLibraryWithResponse(c.ctx, ids[0], req)
	return c.emit(r, err, func() { c.adminLibraries([]apigen.AdminLibrary{*r.JSON200}) })
}

func adminLibraryDelete(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("admin libraries delete"), args, 1, 1)
	if err != nil {
		return err
	}
	ids, err := adminLibraryIDs(c, cl, pos)
	if err != nil {
		return err
	}
	r, err := cl.AdminDeleteLibraryWithResponse(c.ctx, ids[0])
	return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Library deleted.") })
}

func adminRoots(c *cmdCtx, args []string) error {
	fs := c.flags("admin roots")
	pg := pageFlags(fs)
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListMediaRootsWithResponse(c.ctx, &apigen.AdminListMediaRootsParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(rs []apigen.MediaRoot) {
		for _, r := range rs {
			fmt.Fprintln(c.env.Stdout, r.Name)
		}
	})
}

func adminDirs(c *cmdCtx, args []string) error {
	fs := c.flags("admin dirs")
	pg := pageFlags(fs)
	pos, cl, err := c.start(fs, args, 1, 2)
	if err != nil {
		return err
	}
	var path *string
	if len(pos) == 2 {
		path = &pos[1]
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListMediaRootDirectoriesWithResponse(c.ctx, pos[0], &apigen.AdminListMediaRootDirectoriesParams{Path: path, Cursor: cur, Limit: pg.limitPtr()})
	}, func(ds []apigen.Directory) {
		var rows [][]string
		for _, d := range ds {
			rows = append(rows, []string{d.Path, d.Name})
		}
		c.table([]string{"PATH", "NAME"}, rows)
	})
}

func scanLine(s *apigen.Scan) string {
	line := fmt.Sprintf("%s seen=%d added=%d changed=%d removed=%d items+%d items-%d",
		s.State, s.FilesSeen, s.FilesAdded, s.FilesChanged, s.FilesRemoved, s.ItemsAdded, s.ItemsRemoved)
	if c := s.EntryCounts; c != nil { // absent in lists
		line += fmt.Sprintf(" info=%d warn=%d error=%d", c.Info, c.Warning, c.Error)
	}
	return line
}

func (c *cmdCtx) scans(ss []apigen.Scan) {
	var rows [][]string
	for _, s := range ss {
		rows = append(rows, []string{s.ID, s.LibraryID, ms(s.CreatedAt), string(s.Trigger), scanLine(&s)})
	}
	c.table([]string{"ID", "LIBRARY", "CREATED", "TRIGGER", "STATE"}, rows)
}

func adminScanStart(c *cmdCtx, args []string) error {
	fs := c.flags("admin scan start")
	wait := fs.Bool("wait", false, "wait until the scan finishes")
	force := fs.Bool("force", false, "lift the folder_unavailable and mass_missing brakes for this scan: vanished files are marked missing and deleted on the normal schedule")
	interval := fs.Duration("interval", time.Second, "poll interval with --wait")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	ids, err := adminLibraryIDs(c, cl, pos)
	if err != nil {
		return err
	}
	var body apigen.StartScanRequest
	if *force {
		body.Force = force
	}
	r, err := cl.AdminStartScanWithResponse(c.ctx, ids[0], body)
	if !*wait {
		return c.emit(r, err, func() { fmt.Fprintf(c.env.Stdout, "%s %s\n", r.JSON202.ID, scanLine(r.JSON202)) })
	}
	if err := check(r, err); err != nil {
		return err
	}
	id, last := r.JSON202.ID, ""
	for {
		g, err := cl.AdminGetScanWithResponse(c.ctx, id)
		if err := check(g, err); err != nil {
			return err
		}
		s := g.JSON200
		if line := scanLine(s); line != last && !c.g.json {
			fmt.Fprintf(c.env.Stdout, "%s %s\n", id, line)
			last = line
		}
		switch s.State {
		case apigen.ScanStateDone, apigen.ScanStateFailed, apigen.ScanStateCancelled:
			if c.g.json {
				c.printJSON(g.Body)
			}
			if s.State == apigen.ScanStateFailed {
				fmt.Fprintf(c.env.Stderr, "scan failed: %s\n", str(s.Error))
				return errSilent
			}
			return nil
		}
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(*interval):
		}
	}
}

func adminScanList(c *cmdCtx, args []string) error {
	fs := c.flags("admin scan list")
	pg := pageFlags(fs)
	lib := fs.String("library", "", "library ID or name")
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	var libID *string
	if *lib != "" {
		ids, err := adminLibraryIDs(c, cl, []string{*lib})
		if err != nil {
			return err
		}
		libID = &ids[0]
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListScansWithResponse(c.ctx, &apigen.AdminListScansParams{LibraryID: libID, Cursor: cur, Limit: pg.limitPtr()})
	}, c.scans)
}

func adminScanGet(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("admin scan get"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.AdminGetScanWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() {
		c.scans([]apigen.Scan{*r.JSON200})
		if r.JSON200.Error != nil {
			fmt.Fprintf(c.env.Stdout, "error: %s\n", *r.JSON200.Error)
		}
	})
}

func adminScanEntries(c *cmdCtx, args []string) error {
	fs := c.flags("admin scan entries")
	pg := pageFlags(fs)
	sev := fs.String("severity", "", "info|warning|error")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	var sp *apigen.ScanEntrySeverity
	if *sev != "" {
		s := apigen.ScanEntrySeverity(*sev)
		if !s.Valid() {
			return usagef("unknown severity %q", *sev)
		}
		sp = &s
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.AdminListScanEntriesWithResponse(c.ctx, pos[0], &apigen.AdminListScanEntriesParams{Severity: sp, Cursor: cur, Limit: pg.limitPtr()})
	}, func(es []apigen.ScanEntry) {
		var rows [][]string
		for _, e := range es {
			rows = append(rows, []string{string(e.Severity), e.Code, e.RelPath, e.Message})
		}
		c.table([]string{"SEVERITY", "CODE", "PATH", "MESSAGE"}, rows)
	})
}

func adminScanCancel(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("admin scan cancel"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.AdminCancelScanWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { c.scans([]apigen.Scan{*r.JSON200}) })
}

// downloadEncodesText is the worker's download encoding in admin status.
func downloadEncodesText(d apigen.DownloadStatus) string {
	if d.MaxEncodes == nil {
		return "none (the worker does not encode downloads, or did not answer)"
	}
	cache := "off (encodes only while a device fetches)"
	if d.CacheMaxBytes != nil && *d.CacheMaxBytes > 0 {
		cache = fmt.Sprintf("%s of %s", size(d.CacheBytes), size(d.CacheMaxBytes))
	}
	return fmt.Sprintf("%d of %d running, cache %s", i32(d.RunningEncodes), *d.MaxEncodes, cache)
}

// adminSearchStatus prints the search indexes the server runs.
func adminSearchStatus(c *cmdCtx, args []string) error {
	_, cl, err := c.start(c.flags("admin search status"), args, 0, 0)
	if err != nil {
		return err
	}
	r, err := cl.AdminListSearchIndexesWithResponse(c.ctx)
	return c.emit(r, err, func() { c.searchIndexes(r.JSON200.Indexes) })
}

func (c *cmdCtx) searchIndexes(xs []apigen.SearchIndexStatus) {
	if len(xs) == 0 {
		fmt.Fprintln(c.env.Stdout, "No search index is running.")
		return
	}
	var rows [][]string
	for _, x := range xs {
		built := "never"
		if x.BuiltAt != nil {
			built = fmt.Sprintf("%s in %s", ms(*x.BuiltAt), time.Duration(x.BuildDurationMs)*time.Millisecond)
		}
		errText := "-"
		if x.LastError != nil {
			errText = *x.LastError
			if x.LastErrorAt != nil {
				errText = ms(*x.LastErrorAt) + " " + errText
			}
		}
		rows = append(rows, []string{x.Index, string(x.State), fmt.Sprint(x.Documents), size(&x.Bytes), built,
			fmt.Sprintf("%d (newest %d)", x.AppliedSeq, x.NewestSeq), fmt.Sprintf("%d (%d gaps)", x.Lag, x.Gaps), errText})
	}
	c.table([]string{"INDEX", "STATE", "DOCUMENTS", "MEMORY", "BUILT", "APPLIED", "BEHIND", "LAST ERROR"}, rows)
}

// adminSearchRebuild asks for a rebuild; with --wait it returns once the
// new build has replaced the old one.
func adminSearchRebuild(c *cmdCtx, args []string) error {
	fs := c.flags("admin search rebuild")
	wait := fs.Bool("wait", false, "wait until the new build is ready")
	interval := fs.Duration("interval", time.Second, "poll interval with --wait")
	pos, cl, err := c.start(fs, args, 0, 1)
	if err != nil {
		return err
	}
	name := "video"
	if len(pos) == 1 {
		name = pos[0]
	}
	// The build to wait for is one newer than what the index held before
	// the request: a small index can finish its rebuild before the request's
	// own answer is written, so that answer cannot be the reference.
	var before int64
	if *wait {
		g, err := cl.AdminListSearchIndexesWithResponse(c.ctx)
		if err := check(g, err); err != nil {
			return err
		}
		for _, x := range g.JSON200.Indexes {
			if x.Index == name && x.BuiltAt != nil {
				before = *x.BuiltAt
			}
		}
	}
	r, err := cl.AdminRebuildSearchIndexWithResponse(c.ctx, name)
	if !*wait {
		return c.emit(r, err, func() {
			fmt.Fprintf(c.env.Stdout, "Rebuilding %s; searches answer from the current content until it is ready.\n", r.JSON202.Index)
		})
	}
	if err := check(r, err); err != nil {
		return err
	}
	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(*interval):
		}
		g, err := cl.AdminListSearchIndexesWithResponse(c.ctx)
		if err := check(g, err); err != nil {
			return err
		}
		i := slices.IndexFunc(g.JSON200.Indexes, func(x apigen.SearchIndexStatus) bool { return x.Index == name })
		if i < 0 {
			return fmt.Errorf("the %s search index stopped running", name)
		}
		if x := g.JSON200.Indexes[i]; x.State == apigen.SearchIndexStateReady && x.BuiltAt != nil && *x.BuiltAt > before {
			if !c.g.json {
				c.searchIndexes([]apigen.SearchIndexStatus{x})
				return nil
			}
			b, err := json.Marshal(x)
			if err != nil {
				return err
			}
			c.printJSON(b)
			return nil
		}
	}
}
