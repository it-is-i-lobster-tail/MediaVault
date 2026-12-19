package edgecore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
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

// TestSearchPassRefusals: an ended session is 401; search at the core,
// a direct request or a scope too large is told the core; a service off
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

	// More libraries than a pass holds: the user's search is at the core.
	e.searchPolicy(edge.Video, edge.ModeServe, edge.SearchEdge)
	for range (edge.MaxPassBytes-39-edge.MACSize)/16 + 1 {
		e.lib("movies", "vault")
	}
	atCore("scope too large", e.via(), e.owner)
}
