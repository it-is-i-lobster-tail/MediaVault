package edgecore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

const (
	coreOrigin    = "https://core.example/mv"
	objectsOrigin = "https://objects.example"
)

type mintSessions map[string]bool

func (l mintSessions) SessionActive(_ context.Context, id string) (bool, error) { return l[id], nil }

// tixEnv is an enrolled edge, a real keyring, a library owner and a
// second user, over the real catalog and access rights.
type tixEnv struct {
	*invEnv
	kr            *vault.Keyring
	acc           *access.Service
	sess          mintSessions
	owner, viewer auth.Principal
}

func newTixEnv(t *testing.T) *tixEnv {
	t.Helper()
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	e := &tixEnv{kr: kr, sess: mintSessions{}}
	var le *linkEnv
	le = newLinkEnv(t, func(d *Deps) {
		e.acc = access.New(d.DB, accesstest.Keys{}, func() time.Time { return le.now })
		d.Keys, d.Catalog, d.Rights, d.Sessions, d.PublicURL = kr, blobs.New(d.DB, nil, nil, nil), e.acc, e.sess, coreOrigin
	})
	r := le.enrol(le.addEdge(edgeA))
	e.invEnv = &invEnv{linkEnv: le, cred: r.Credential, policy: edge.Default(), libs: newLibraryMaker(t, le.d, e.acc)}
	user := func() auth.Principal {
		p := auth.Principal{UserID: db.NewID(), SessionID: db.NewID()}
		e.exec(`INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, 'u', 1, 1)`, p.UserID)
		e.sess[p.SessionID] = true
		return p
	}
	e.owner, e.viewer = user(), user()
	return e
}

// lib adds a library the owner owns.
func (e *tixEnv) lib(kind, mode string) string {
	return e.libraryOf(e.owner.UserID, kind, mode)
}

func (e *tixEnv) policy(change func(p *edge.Policy)) {
	e.setPolicy(change)
	e.svc.changed()
}

// via is a request's context as the edge gate leaves it.
func (e *tixEnv) via() context.Context {
	en, ok := e.svc.activeEntry(context.Background())
	if !ok {
		e.t.Fatal("no active edge")
	}
	return edge.WithEntry(edge.WithVia(context.Background()), en)
}

func (e *tixEnv) mint(ctx context.Context, p auth.Principal, blob string) (ObjectTicket, error) {
	return e.svc.Ticket(ctx, p, blob, edge.Video, "")
}

func (e *tixEnv) mustMint(ctx context.Context, p auth.Principal, blob string) (ObjectTicket, string) {
	e.t.Helper()
	ot, err := e.mint(ctx, p, blob)
	if err != nil {
		e.t.Fatalf("mint: %v", err)
	}
	origin := coreOrigin
	if ot.Edge {
		origin = objectsOrigin
	}
	tok, ok := strings.CutPrefix(ot.URL, origin+"/o/v1/")
	if !ok || len(tok) != edge.TicketTextLen {
		e.t.Fatalf("url %q (edge %v)", ot.URL, ot.Edge)
	}
	return ot, tok
}

func (e *tixEnv) rev() uint64 {
	e.t.Helper()
	r, err := e.acc.Revision(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return uint64(r)
}

func (e *tixEnv) keys() (edgeKey, otherEdge, core, coreAud vault.Key) {
	edgeKey, _ = e.kr.EdgeTicketKey(edgeA)
	otherEdge, _ = e.kr.EdgeTicketKey(edgeB)
	core, _ = e.kr.CoreTicketKey()
	coreAud, _ = e.kr.CoreAudienceTicketKey()
	return
}

func placeVideo(lib, objects string) func(p *edge.Policy) {
	return func(p *edge.Policy) {
		p.Services.Video = serve(edge.ArtworkPlaced)
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierHot, objects)}
	}
}

// TestTicketThroughTheEdge: a placed, committed object asked for through
// the edge gets an edge ticket that verifies with that edge's key and no
// other, carrying the caller's session and the access revision; asked
// for directly it gets a core ticket on the core's own origin.
func TestTicketThroughTheEdge(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	edgeKey, otherEdge, core, coreAud := e.keys()
	rev := e.rev()

	ot, tok := e.mustMint(e.via(), e.owner, b)
	if !ot.Edge || ot.Expires != e.now.Add(edge.MaxTicketLife).UnixMilli() {
		t.Fatalf("through the edge: %+v", ot)
	}
	tk, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev, e.now)
	if err != nil {
		t.Fatalf("the edge's key does not verify its ticket: %v", err)
	}
	if tk.Blob != b || tk.Session != e.owner.SessionID || tk.Service != edge.Video || tk.AccessRevision != rev || tk.Expires != ot.Expires {
		t.Fatalf("ticket %+v", tk)
	}
	if _, err := edge.VerifyCore(tok, edgeKey, core, edgeA, rev, e.now); err != nil {
		t.Fatalf("the core's miss-fetch check refuses it: %v", err)
	}
	for name, err := range map[string]error{
		"another edge's key":         func() error { _, err := edge.VerifyEdge(tok, otherEdge, edgeB, rev, e.now); return err }(),
		"another edge's key, our id": func() error { _, err := edge.VerifyEdge(tok, otherEdge, edgeA, rev, e.now); return err }(),
		"the core's keys":            func() error { _, err := edge.VerifyCore(tok, coreAud, core, "", rev, e.now); return err }(),
		"the core key as edge key":   func() error { _, err := edge.VerifyEdge(tok, core, edgeA, rev, e.now); return err }(),
		"a newer revision":           func() error { _, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev+1, e.now); return err }(),
	} {
		if err == nil {
			t.Errorf("verifies with %s", name)
		}
	}

	// A new enrolment is a new id, so a new derived key: the old ticket
	// is nothing to it.
	newID := db.NewID()
	newKey, _ := e.kr.EdgeTicketKey(newID)
	if _, err := edge.VerifyEdge(tok, newKey, newID, rev, e.now); err == nil {
		t.Error("an old id's ticket verifies for a new id")
	}

	ot, tok = e.mustMint(context.Background(), e.owner, b)
	if ot.Edge {
		t.Fatal("a direct request got an edge ticket")
	}
	if _, err := edge.VerifyCore(tok, coreAud, core, "", rev, e.now); err != nil {
		t.Fatalf("a core ticket does not verify at the core: %v", err)
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev, e.now); err == nil {
		t.Error("a core ticket verifies at the edge")
	}
}

// TestTicketAudience: only a serve-mode service whose placements (or
// artwork setting) cover a vault library's object gets the edge.
func TestTicketAudience(t *testing.T) {
	e := newTixEnv(t)
	placed, unplaced := e.lib("movies", "vault"), e.lib("movies", "vault")
	native := e.lib("shows", "native")
	obj := func(lib string, k blobs.Kind) string { return e.blob(lib, k, blobs.Committed, false) }
	orig, rend, art := obj(placed, blobs.Original), obj(placed, blobs.Rendition), obj(placed, blobs.Artwork)
	side := obj(placed, blobs.Sidecar)
	unOrig, unArt := obj(unplaced, blobs.Original), obj(unplaced, blobs.Artwork)
	natOrig := obj(native, blobs.Original)

	for _, c := range []struct {
		name   string
		policy func(p *edge.Policy)
		edge   map[string]bool // blob -> edge audience; the rest core
	}{
		{"pass", func(p *edge.Policy) {
			placeVideo(placed, edge.ObjectsAll)(p)
			p.Services.Video = &edge.ServicePolicy{Mode: edge.ModePass}
		}, nil},
		{"originals", placeVideo(placed, edge.ObjectsOriginals), map[string]bool{orig: true, art: true}},
		{"all objects", placeVideo(placed, edge.ObjectsAll), map[string]bool{orig: true, rend: true, art: true}},
		{"artwork all", func(p *edge.Policy) {
			placeVideo(placed, edge.ObjectsOriginals)(p)
			p.Services.Video.Artwork = edge.ArtworkAll
		}, map[string]bool{orig: true, art: true, unArt: true}},
		{"artwork on demand", func(p *edge.Policy) {
			placeVideo(placed, edge.ObjectsOriginals)(p)
			p.Services.Video.Artwork = edge.ArtworkOnDemand
		}, map[string]bool{orig: true, art: true, unArt: true}},
		{"artwork off", func(p *edge.Policy) {
			placeVideo(placed, edge.ObjectsOriginals)(p)
			p.Services.Video.Artwork = edge.ArtworkOff
		}, map[string]bool{orig: true}},
		{"native placed", func(p *edge.Policy) {
			p.Services.Video = serve(edge.ArtworkPlaced)
			p.Placements = []edge.Placement{place(edge.Video, native, edge.TierHot, edge.ObjectsAll)}
		}, nil},
	} {
		e.policy(c.policy)
		for _, b := range []string{orig, rend, art, side, unOrig, unArt, natOrig} {
			ot, _ := e.mustMint(e.via(), e.owner, b)
			if ot.Edge != c.edge[b] {
				t.Errorf("%s: blob %s: edge %v, want %v", c.name, b, ot.Edge, c.edge[b])
			}
			if ot, _ := e.mustMint(context.Background(), e.owner, b); ot.Edge {
				t.Errorf("%s: a direct request for %s got an edge ticket", c.name, b)
			}
		}
	}
}

// TestTicketRefusals: no ticket for what is not committed and sound, not
// the caller's to see, of a service the edge has off, or on an ended
// session; direct requests are refused the same way except for the edge.
func TestTicketRefusals(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	ok := e.blob(lib, blobs.Original, blobs.Committed, false)
	staging := e.blob(lib, blobs.Original, blobs.Staging, false)
	retired := e.blob(lib, blobs.Original, blobs.Retired, false)
	damaged := e.blob(lib, blobs.Original, blobs.Committed, true)
	e.policy(placeVideo(lib, edge.ObjectsAll))

	ended := auth.Principal{UserID: e.owner.UserID, SessionID: db.NewID()}
	direct, via := context.Background(), e.via()
	for _, c := range []struct {
		name string
		ctx  context.Context
		p    auth.Principal
		blob string
		sv   edge.Service
		want error
	}{
		{"staging", via, e.owner, staging, edge.Video, ErrNoTicket},
		{"retired", via, e.owner, retired, edge.Video, ErrNoTicket},
		{"staging, direct", direct, e.owner, staging, edge.Video, ErrNoTicket},
		{"retired, direct", direct, e.owner, retired, edge.Video, ErrNoTicket},
		{"unknown", via, e.owner, db.NewID(), edge.Video, ErrNoTicket},
		{"not a uuid", direct, e.owner, "x", edge.Video, ErrNoTicket},
		{"damaged", via, e.owner, damaged, edge.Video, ErrMediaUnavailable},
		{"damaged, direct", direct, e.owner, damaged, edge.Video, ErrMediaUnavailable},
		{"damaged, no right", via, e.viewer, damaged, edge.Video, ErrNoTicket},
		{"no right", via, e.viewer, ok, edge.Video, ErrNoTicket},
		{"no right, direct", direct, e.viewer, ok, edge.Video, ErrNoTicket},
		{"ended session", via, ended, ok, edge.Video, auth.ErrUnauthenticated},
		{"ended session, direct", direct, ended, ok, edge.Video, auth.ErrUnauthenticated},
		{"another service", direct, e.owner, ok, edge.Music, ErrNoTicket},
		{"no service", direct, e.owner, ok, "", ErrNoTicket},
		{"through the edge, past the gate", edge.WithVia(direct), e.owner, ok, edge.Video, ErrNoTicket},
	} {
		if _, err := e.svc.Ticket(c.ctx, c.p, c.blob, c.sv, ""); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// Signed out after the token check: the next mint refuses.
	delete(e.sess, e.owner.SessionID)
	if _, err := e.mint(via, e.owner, ok); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("signed out: %v", err)
	}
	e.sess[e.owner.SessionID] = true

	// The service off at the edge: nothing through it, the core directly.
	e.policy(func(p *edge.Policy) { p.Services.Video = nil; p.Placements = []edge.Placement{} })
	if _, err := e.mint(e.via(), e.owner, ok); !errors.Is(err, ErrNoTicket) {
		t.Errorf("service off through the edge: %v", err)
	}
	if ot, _ := e.mustMint(direct, e.owner, ok); ot.Edge {
		t.Error("service off: a direct request got an edge ticket")
	}
}

// TestTicketShareExpiryAndRevision: a ticket made under a share expires
// with it and carries the revision of the set it was made from; a revoke
// makes it stale, refuses the next mint and moves later ones on.
func TestTicketShareExpiryAndRevision(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	ctx := context.Background()
	until := e.now.Add(2 * time.Minute).UnixMilli()
	sh, err := e.acc.Share(ctx, access.Actor{UserID: e.owner.UserID}, access.ShareInput{
		Kind: access.KindLibrary, ResourceID: lib, GranteeID: e.viewer.UserID, Action: access.View, ExpiresAt: until,
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := e.acc.For(ctx, e.viewer.UserID, 0)
	if err != nil {
		t.Fatal(err)
	}
	ot, tok := e.mustMint(e.via(), e.viewer, b)
	if ot.Expires != until || ot.Expires > set.ValidUntil {
		t.Fatalf("expires %d, want the share's end %d", ot.Expires, until)
	}
	edgeKey, _, _, _ := e.keys()
	tk, err := edge.VerifyEdge(tok, edgeKey, edgeA, e.rev(), e.now)
	if err != nil || tk.AccessRevision != uint64(set.Revision) {
		t.Fatalf("revision %d (%v), want the set's %d", tk.AccessRevision, err, set.Revision)
	}
	_, ownTok := e.mustMint(e.via(), e.owner, b)

	if err := e.acc.Revoke(ctx, access.Actor{UserID: e.owner.UserID}, sh.ID); err != nil {
		t.Fatal(err)
	}
	after := e.rev()
	if after <= tk.AccessRevision {
		t.Fatalf("revoke left the revision at %d", after)
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, after, e.now); err == nil {
		t.Error("a ticket from before the revoke verifies after it")
	}
	if _, err := e.mint(e.via(), e.viewer, b); !errors.Is(err, ErrNoTicket) {
		t.Errorf("mint after the revoke: %v", err)
	}
	if _, err := edge.VerifyEdge(ownTok, edgeKey, edgeA, after, e.now); err == nil {
		t.Error("the owner's old ticket verifies at the new revision")
	}
	_, ownTok = e.mustMint(e.via(), e.owner, b)
	if tk, err := edge.VerifyEdge(ownTok, edgeKey, edgeA, after, e.now); err != nil || tk.AccessRevision != after {
		t.Errorf("the next mint carries %d (%v), want %d", tk.AccessRevision, err, after)
	}

}

// TestRetiredHeldBlob: a blob retired while a reader holds it gets no
// new ticket, for its owner or a member, the same 404 as an unknown blob;
// a ticket made before runs to its own expiry.
func TestRetiredHeldBlob(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	ctx := context.Background()
	if _, err := e.acc.Share(ctx, access.Actor{UserID: e.owner.UserID}, access.ShareInput{
		Kind: access.KindLibrary, ResourceID: lib, GranteeID: e.viewer.UserID, Action: access.View,
	}); err != nil {
		t.Fatal(err)
	}
	rev := e.rev()
	ot, tok := e.mustMint(e.via(), e.viewer, b)
	_, coreTok := e.mustMint(ctx, e.owner, b)

	cat := blobs.New(e.d, nil, nil, nil)
	// Holds count on the wall clock, not the test's.
	if err := cat.Hold(ctx, b, "reader", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, e.d, func(tx *sql.Tx) error { return cat.Retire(ctx, tx, b, time.Hour) }); err != nil {
		t.Fatal(err)
	}
	if held, err := cat.Held(ctx, b); err != nil || !held {
		t.Fatalf("held %v %v", held, err)
	}
	unknown := db.NewID()
	for _, c := range []struct {
		name string
		ctx  context.Context
		p    auth.Principal
	}{{"owner", ctx, e.owner}, {"owner, via", e.via(), e.owner}, {"member", ctx, e.viewer}, {"member, via", e.via(), e.viewer}} {
		_, errRetired := e.mint(c.ctx, c.p, b)
		_, errUnknown := e.mint(c.ctx, c.p, unknown)
		if errRetired != ErrNoTicket || errUnknown != ErrNoTicket {
			t.Errorf("%s: retired %v, unknown %v", c.name, errRetired, errUnknown)
		}
	}

	edgeKey, _, core, coreAud := e.keys()
	before := time.UnixMilli(ot.Expires - 1)
	if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev, before); err != nil {
		t.Errorf("an edge ticket made before the retire stopped short of its expiry: %v", err)
	}
	if _, err := edge.VerifyCore(coreTok, coreAud, core, "", rev, before); err != nil {
		t.Errorf("a core ticket made before the retire stopped short of its expiry: %v", err)
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev, time.UnixMilli(ot.Expires)); err == nil {
		t.Error("the ticket outlives its expiry")
	}
}
