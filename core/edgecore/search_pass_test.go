package edgecore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

func setService(p *edge.Policy, sv edge.Service, sp *edge.ServicePolicy) {
	switch sv {
	case edge.Video:
		p.Services.Video = sp
	case edge.Music:
		p.Services.Music = sp
	}
}

func (e *tixEnv) searchPolicy(sv edge.Service, mode, search string) {
	e.policy(func(p *edge.Policy) { setService(p, sv, &edge.ServicePolicy{Mode: mode, Search: search}) })
}

func (e *tixEnv) share(kind access.Kind, ref string, to auth.Principal, until int64) access.Share {
	e.t.Helper()
	sh, err := e.acc.Share(context.Background(), access.Actor{UserID: e.owner.UserID}, access.ShareInput{
		Kind: kind, ResourceID: ref, GranteeID: to.UserID, Action: access.View, ExpiresAt: until,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return sh
}

func (e *tixEnv) verifyPass(sp SearchPass, sv edge.Service) edge.Pass {
	e.t.Helper()
	if !sp.Edge || sp.URL != objectsOrigin || sp.Pass == "" {
		e.t.Fatalf("pass %+v", sp)
	}
	key, _ := e.kr.EdgeTicketKey(edgeA)
	ps, err := edge.VerifyPass(sp.Pass, key, edgeA, sv, e.rev(), e.now)
	if err != nil || ps.Expires != sp.Expires {
		e.t.Fatalf("verify: %+v %v", ps, err)
	}
	return ps
}

// TestSearchPassScope: through the edge with video search there, a pass
// for the caller's session carrying the libraries of video the user may
// view (own and shared, never another service's or a stranger's), the
// titles shared with them, the current access revision, 5 minutes'
// life, and it verifies with this edge's key only.
func TestSearchPassScope(t *testing.T) {
	e := newTixEnv(t)
	own, shared, hidden, music := e.lib("movies", "vault"), e.lib("shows", "native"), e.lib("movies", "vault"), e.lib("music", "vault")
	title := db.NewID()
	e.acc.RegisterTitles([]string{"movies"}, func(_ context.Context, id string) (string, error) {
		if id == title {
			return hidden, nil
		}
		return "", access.ErrNotFound
	})
	e.share(access.KindLibrary, shared, e.viewer, 0)
	e.share(access.KindLibrary, music, e.viewer, 0)
	e.share(access.KindTitle, title, e.viewer, 0)
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchEdge)

	sp, err := e.svc.SearchPass(e.via(), e.owner, edge.Video)
	if err != nil {
		t.Fatal(err)
	}
	ps := e.verifyPass(sp, edge.Video)
	if ps.Session != e.owner.SessionID || ps.AccessRevision != e.rev() || ps.Expires != e.now.Add(edge.PassLife).UnixMilli() ||
		ps.Scope.AllLibraries || !slices.Equal(ps.Scope.Libraries, sorted(own, shared, hidden)) || len(ps.Scope.Titles) != 0 {
		t.Fatalf("owner's pass: %+v", ps)
	}
	sp, err = e.svc.SearchPass(e.via(), e.viewer, edge.Video)
	if err != nil {
		t.Fatal(err)
	}
	ps = e.verifyPass(sp, edge.Video)
	if ps.Session != e.viewer.SessionID || !slices.Equal(ps.Scope.Libraries, []string{shared}) || !slices.Equal(ps.Scope.Titles, []string{title}) {
		t.Fatalf("viewer's pass: %+v", ps)
	}
	// Another edge's key, or the music service, refuse it.
	_, other, _, _ := e.keys()
	if _, err := edge.VerifyPass(sp.Pass, other, edgeB, edge.Video, 0, e.now); err == nil {
		t.Error("another edge's key verified the pass")
	}
	key, _ := e.kr.EdgeTicketKey(edgeA)
	if _, err := edge.VerifyPass(sp.Pass, key, edgeA, edge.Music, 0, e.now); err == nil {
		t.Error("the video pass verified for music")
	}
	// A stranger sees nothing: an empty scope, not someone else's.
	stranger := auth.Principal{UserID: db.NewID(), SessionID: db.NewID()}
	e.exec(`INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, 'x', 1, 1)`, stranger.UserID)
	e.sess[stranger.SessionID] = true
	sp, err = e.svc.SearchPass(e.via(), stranger, edge.Video)
	if err != nil {
		t.Fatal(err)
	}
	if ps := e.verifyPass(sp, edge.Video); len(ps.Scope.Libraries) != 0 || len(ps.Scope.Titles) != 0 {
		t.Fatalf("stranger's scope: %+v", ps.Scope)
	}
}

// TestSearchPassExpiryAndRevision: a share ending within 5 minutes caps
// the pass; a revoke moves the revision on, so the old pass is refused
// and the next one drops the library.
func TestSearchPassExpiryAndRevision(t *testing.T) {
	e := newTixEnv(t)
	lib, other := e.lib("movies", "vault"), e.lib("movies", "vault")
	until := e.now.Add(2 * time.Minute).UnixMilli()
	sh := e.share(access.KindLibrary, lib, e.viewer, until)
	e.share(access.KindLibrary, other, e.viewer, 0)
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchEdge)
	sp, err := e.svc.SearchPass(e.via(), e.viewer, edge.Video)
	if err != nil {
		t.Fatal(err)
	}
	old := e.verifyPass(sp, edge.Video)
	if sp.Expires != until {
		t.Fatalf("expires %d, want the share's %d", sp.Expires, until)
	}
	if err := e.acc.Revoke(context.Background(), access.Actor{UserID: e.owner.UserID}, sh.ID); err != nil {
		t.Fatal(err)
	}
	key, _ := e.kr.EdgeTicketKey(edgeA)
	if _, err := edge.VerifyPass(sp.Pass, key, edgeA, edge.Video, e.rev(), e.now); err == nil {
		t.Fatal("a pass minted before the revoke still verifies")
	}
	sp, err = e.svc.SearchPass(e.via(), e.viewer, edge.Video)
	if err != nil {
		t.Fatal(err)
	}
	ps := e.verifyPass(sp, edge.Video)
	if ps.AccessRevision <= old.AccessRevision || !slices.Equal(ps.Scope.Libraries, []string{other}) ||
		ps.Expires != e.now.Add(edge.PassLife).UnixMilli() {
		t.Fatalf("after the revoke: %+v (before %+v)", ps, old)
	}
}

// TestSearchPassRefusals: an ended session is 401; search at the core
// or a direct request is told the core; a service off
// here, search off, web, or a request through the edge that passed no
// gate is service_unavailable_here; search: edge cannot be stored under
// pass.
func TestSearchPassRefusals(t *testing.T) {
	e := newTixEnv(t)
	e.lib("movies", "vault")
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchEdge)
	unavailable := func(name string, ctx context.Context, sv edge.Service) {
		t.Helper()
		_, err := e.svc.SearchPass(ctx, e.owner, sv)
		if err != ErrSearchUnavailableHere {
			t.Errorf("%s: %v, want service_unavailable_here", name, err)
		}
	}
	atCore := func(name string, ctx context.Context, p auth.Principal) {
		t.Helper()
		sp, err := e.svc.SearchPass(ctx, p, edge.Video)
		if err != nil || sp.Edge || sp.Pass != "" {
			t.Errorf("%s: %+v %v, want the core", name, sp, err)
		}
	}
	atCore("direct", context.Background(), e.owner)
	unavailable("web", e.via(), edge.Web)
	unavailable("unknown", e.via(), "photos")
	unavailable("music off", e.via(), edge.Music)
	unavailable("no gate", edge.WithVia(context.Background()), edge.Video)

	ended := e.owner
	ended.SessionID = db.NewID()
	if _, err := e.svc.SearchPass(e.via(), ended, edge.Video); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("ended session: %v", err)
	}
	if _, err := e.svc.SearchPass(e.via(), auth.Principal{UserID: e.owner.UserID}, edge.Video); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("no session: %v", err)
	}

	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchCore)
	atCore("search at the core", e.via(), e.owner)
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchOff)
	unavailable("search off", e.via(), edge.Video)
	e.searchPolicy(edge.Video, edge.ModePass, "")
	atCore("pass mode", e.via(), e.owner)
	bad := edge.Default()
	bad.Services.Video = &edge.ServicePolicy{Mode: edge.ModePass, Search: edge.SearchEdge}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "services.video.search") {
		t.Errorf("pass with search at the edge: %v", err)
	}
	e.searchPolicy(edge.Video, edge.ModeOff, "")
	unavailable("video off", e.via(), edge.Video)

}

// TestSearchPassCap: a scope of edge.MaxPassIDs ids, libraries and title
// shares together, gets a pass holding all of them; one id more is 409
// search_scope_too_large, never an answer that sends the user to the
// core. Another service's libraries do not count.
func TestSearchPassCap(t *testing.T) {
	e := newTixEnv(t)
	const titles = 10
	libs := make([]string, 0, edge.MaxPassIDs-titles)
	err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error {
		add := func(kind string) (string, error) {
			id := db.NewID()
			_, err := tx.ExecContext(context.Background(), `INSERT INTO libraries (id, name, kind, created_at, updated_at, source_mode, owner_id) VALUES (?, ?, ?, 1, 1, 'vault', ?)`,
				id, id, kind, e.viewer.UserID)
			return id, err
		}
		for range edge.MaxPassIDs - titles {
			id, err := add("movies")
			if err != nil {
				return err
			}
			libs = append(libs, id)
		}
		_, err := add("music")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	home := e.lib("movies", "vault")
	var ids []string
	e.acc.RegisterTitles([]string{"movies"}, func(_ context.Context, id string) (string, error) {
		if slices.Contains(ids, id) {
			return home, nil
		}
		return "", access.ErrNotFound
	})
	for range titles {
		ids = append(ids, db.NewID())
		e.share(access.KindTitle, ids[len(ids)-1], e.viewer, 0)
	}
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchEdge)

	sp, err := e.svc.SearchPass(e.via(), e.viewer, edge.Video)
	if err != nil {
		t.Fatalf("%d ids: %v", edge.MaxPassIDs, err)
	}
	ps := e.verifyPass(sp, edge.Video)
	if !slices.Equal(ps.Scope.Libraries, sorted(libs...)) || !slices.Equal(ps.Scope.Titles, sorted(ids...)) {
		t.Fatalf("%d ids: %d libraries, %d titles", edge.MaxPassIDs, len(ps.Scope.Libraries), len(ps.Scope.Titles))
	}

	ids = append(ids, db.NewID())
	e.share(access.KindTitle, ids[len(ids)-1], e.viewer, 0)
	sp, err = e.svc.SearchPass(e.via(), e.viewer, edge.Video)
	if err != ErrSearchScopeTooLarge || sp.Edge || sp.Pass != "" {
		t.Fatalf("%d ids: %+v %v, want search_scope_too_large", edge.MaxPassIDs+1, sp, err)
	}
	var he *httpapi.Error
	if !errors.As(err, &he) || he.Status != 409 || he.Code != "search_scope_too_large" {
		t.Fatalf("the refusal: %+v", he)
	}
}

// TestSearchRevokeDrops: revoking a title share or a library share moves
// the access revision on, so a pass minted before is refused, and the
// next pass leaves the title or the library out; withdrawing a library
// from the edge drops its documents from the snapshot (a pull begun
// before starts again) and makes the next change of one a delete.
func TestSearchRevokeDrops(t *testing.T) {
	e := newTixEnv(t)
	lib, kept := e.lib("movies", "vault"), e.lib("movies", "vault")
	title := db.NewID()
	e.acc.RegisterTitles([]string{"movies"}, func(_ context.Context, id string) (string, error) {
		if id == title {
			return kept, nil
		}
		return "", access.ErrNotFound
	})
	libShare := e.share(access.KindLibrary, lib, e.viewer, 0)
	titleShare := e.share(access.KindTitle, title, e.viewer, 0)
	e.policy(func(p *edge.Policy) {
		p.Services.Video = searchEdge(edge.IndexPlaced)
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals), place(edge.Video, kept, edge.TierCold, edge.ObjectsOriginals)}
	})
	key, _ := e.kr.EdgeTicketKey(edgeA)
	mint := func() edge.Pass {
		t.Helper()
		sp, err := e.svc.SearchPass(e.via(), e.viewer, edge.Video)
		if err != nil {
			t.Fatal(err)
		}
		return e.verifyPass(sp, edge.Video)
	}
	revoke := func(name string, id string) {
		t.Helper()
		sp, err := e.svc.SearchPass(e.via(), e.viewer, edge.Video)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.acc.Revoke(context.Background(), access.Actor{UserID: e.owner.UserID}, id); err != nil {
			t.Fatal(err)
		}
		if _, err := edge.VerifyPass(sp.Pass, key, edgeA, edge.Video, e.rev(), e.now); err == nil {
			t.Fatalf("%s: a pass minted before the revoke still verifies", name)
		}
	}
	if ps := mint(); !slices.Equal(ps.Scope.Libraries, []string{lib}) || !slices.Equal(ps.Scope.Titles, []string{title}) {
		t.Fatalf("before: %+v", ps.Scope)
	}
	revoke("title share", titleShare.ID)
	if ps := mint(); !slices.Equal(ps.Scope.Libraries, []string{lib}) || len(ps.Scope.Titles) != 0 {
		t.Fatalf("after the title share: %+v", ps.Scope)
	}
	revoke("library share", libShare.ID)
	if ps := mint(); len(ps.Scope.Libraries) != 0 || len(ps.Scope.Titles) != 0 {
		t.Fatalf("after the library share: %+v", ps.Scope)
	}

	// The edge's own access to the library.
	se := &searchEnv{invEnv: e.invEnv, video: &fakeIndex{name: "video", docs: map[SearchKey]SearchDoc{}, ready: true}}
	e.svc.SetSearchIndex(edge.Video, se.video)
	se.put(se.video, "movie", "gone", lib, "Withdrawn")
	se.put(se.video, "movie", "stays", kept, "Kept")
	page, docs, _ := se.snapshot("video", 1)
	if !slices.Equal(docIDs(docs), []string{"gone", "stays"}) {
		t.Fatalf("before the withdrawal: %v", docIDs(docs))
	}
	first := se.get("/edge/v1/search/video/snapshot?limit=1", "")
	var fp edgegen.SearchSnapshotPage
	if json.Unmarshal(first.body, &fp) != nil || fp.NextCursor == nil {
		t.Fatalf("first page: %s", first.body)
	}
	e.policy(func(p *edge.Policy) {
		p.Placements = []edge.Placement{place(edge.Video, kept, edge.TierCold, edge.ObjectsOriginals)}
	})
	se.problem(se.get("/edge/v1/search/video/snapshot?limit=1&cursor="+url.QueryEscape(*fp.NextCursor), ""), 410, "snapshot_required")
	if _, docs, _ := se.snapshot("video", 1); !slices.Equal(docIDs(docs), []string{"stays"}) {
		t.Fatalf("after the withdrawal: %v", docIDs(docs))
	}
	se.put(se.video, "movie", "gone", lib, "Withdrawn, edited")
	a := se.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", page.Seq), "")
	var cp edgegen.SearchChangePage
	if a.status != 200 || json.Unmarshal(a.body, &cp) != nil || !slices.Equal(cp.Libraries, []string{kept}) ||
		len(cp.Items) != 1 || cp.Items[0].ID != "gone" || cp.Items[0].Op != edgegen.SearchChangeOpDelete || cp.Items[0].Document != nil {
		t.Fatalf("changes after the withdrawal: %d %s", a.status, a.body)
	}
}
