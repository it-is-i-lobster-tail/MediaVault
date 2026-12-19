package edgecore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestTicketTitleShare: a title share lets the grantee have tickets only
// under that title's id; another title's id, no id, an expired share and
// a revoked one get the unknown-blob refusal.
func TestTicketTitleShare(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	t1, t2 := db.NewID(), db.NewID()
	e.acc.RegisterTitles([]string{"movies"}, func(_ context.Context, id string) (string, error) {
		if id == t1 || id == t2 {
			return lib, nil
		}
		return "", access.ErrNotFound
	})
	ctx := context.Background()
	until := e.now.Add(10 * time.Minute).UnixMilli()
	sh, err := e.acc.Share(ctx, access.Actor{UserID: e.owner.UserID}, access.ShareInput{
		Kind: access.KindTitle, ResourceID: t1, GranteeID: e.viewer.UserID, Action: access.View, ExpiresAt: until,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ot, err := e.svc.Ticket(e.via(), e.viewer, b, edge.Video, t1); err != nil || ot.Expires != until {
		t.Fatalf("own title: %+v %v", ot, err)
	}
	for name, title := range map[string]string{"other title": t2, "no title": "", "unknown title": db.NewID()} {
		if _, err := e.svc.Ticket(e.via(), e.viewer, b, edge.Video, title); err != ErrNoTicket {
			t.Errorf("%s: %v, want the 404", name, err)
		}
	}
	// A title id must not widen the owner's or a stranger's rights.
	stranger := e.viewer
	stranger.UserID = db.NewID()
	e.exec(`INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, 'x', 1, 1)`, stranger.UserID)
	if _, err := e.svc.Ticket(e.via(), stranger, b, edge.Video, t1); err != ErrNoTicket {
		t.Errorf("stranger naming a shared title: %v", err)
	}
	// Expired by the clock: the next mint refuses, no ticket for the past.
	e.now = e.now.Add(11 * time.Minute)
	if _, err := e.svc.Ticket(e.via(), e.viewer, b, edge.Video, t1); err != ErrNoTicket {
		t.Errorf("expired share: %v", err)
	}
	e.now = e.now.Add(-11 * time.Minute)
	if err := e.acc.Revoke(ctx, access.Actor{UserID: e.owner.UserID}, sh.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Ticket(e.via(), e.viewer, b, edge.Video, t1); err != ErrNoTicket {
		t.Errorf("revoked share: %v", err)
	}
}

// TestTicketDisabledAndOthers: a disabled user's set is empty, so their
// live-looking session mints nothing; refusals for a stranger's library,
// a disabled user and an unknown blob are one and the same value.
func TestTicketDisabledAndOthers(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	e.mustMint(e.via(), e.owner, b)
	e.exec(`UPDATE users SET disabled = 1 WHERE id = ?`, e.owner.UserID)
	e.exec(`UPDATE access_state SET revision = revision + 1`)
	_, errDisabled := e.mint(e.via(), e.owner, b)
	_, errStranger := e.mint(e.via(), e.viewer, b)
	_, errUnknown := e.mint(e.via(), e.viewer, db.NewID())
	if errDisabled != ErrNoTicket || errStranger != ErrNoTicket || errUnknown != ErrNoTicket {
		t.Errorf("disabled %v, stranger %v, unknown %v", errDisabled, errStranger, errUnknown)
	}
}

// TestTicketAudienceConfusion: an edge ticket is no core ticket and the
// reverse; another edge's key, a re-enrolled edge's new id and a core
// verifier asked for the wrong audience all refuse.
func TestTicketAudienceConfusion(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	rev := e.rev()
	_, edgeTok := e.mustMint(e.via(), e.owner, b)
	_, coreTok := e.mustMint(context.Background(), e.owner, b)
	edgeKey, otherKey, core, coreAud := e.keys()
	now := e.now

	ok := func(name string, err error, want bool) {
		t.Helper()
		if (err == nil) != want {
			t.Errorf("%s: err %v, want ok=%v", name, err, want)
		}
	}
	_, err := edge.VerifyEdge(edgeTok, edgeKey, edgeA, rev, now)
	ok("edge ticket at its edge", err, true)
	_, err = edge.VerifyEdge(edgeTok, otherKey, edgeB, rev, now)
	ok("edge ticket at another edge", err, false)
	_, err = edge.VerifyEdge(edgeTok, edgeKey, edgeB, rev, now)
	ok("edge ticket, right key, other id", err, false)
	_, err = edge.VerifyEdge(edgeTok, otherKey, edgeA, rev, now)
	ok("edge ticket, other key, right id", err, false)
	_, err = edge.VerifyEdge(coreTok, coreAud, "00000000-0000-4000-8000-000000000000", rev, now)
	ok("core ticket at an edge", err, false)
	_, err = edge.VerifyEdge(coreTok, edgeKey, edgeA, rev, now)
	ok("core ticket, edge's key and id", err, false)
	_, err = edge.VerifyCore(edgeTok, coreAud, core, "", rev, now)
	ok("edge ticket at the core's own route", err, false)
	_, err = edge.VerifyCore(edgeTok, edgeKey, core, "", rev, now)
	ok("edge ticket at the core's own route, edge key", err, false)
	_, err = edge.VerifyCore(coreTok, edgeKey, core, edgeA, rev, now)
	ok("core ticket as a miss-fetch of an edge", err, false)
	_, err = edge.VerifyCore(coreTok, coreAud, core, "", rev, now)
	ok("core ticket at the core", err, true)
	_, err = edge.VerifyCore(edgeTok, edgeKey, core, edgeA, rev, now)
	ok("edge ticket forwarded by its edge", err, true)
	_, err = edge.VerifyCore(edgeTok, otherKey, core, edgeB, rev, now)
	ok("edge ticket forwarded by another edge", err, false)
	_, err = edge.VerifyCore(coreTok, coreAud, coreAud, "", rev, now)
	ok("core MAC with the wrong second key", err, false)

	// Re-enrolment: a new edge id derives a new key; the old tickets
	// verify under neither.
	newID := db.NewID()
	newKey, err2 := e.kr.EdgeTicketKey(newID)
	if err2 != nil {
		t.Fatal(err2)
	}
	_, err = edge.VerifyEdge(edgeTok, newKey, newID, rev, now)
	ok("old ticket at the re-enrolled edge", err, false)
	_, err = edge.VerifyEdge(edgeTok, newKey, edgeA, rev, now)
	ok("old ticket, new key, old id", err, false)
}

// TestTicketExpiryAndSkew: the expiry is the day's cap with no share, the
// share's end when sooner, and a share beyond a day is capped; the
// verifier accepts the ticket to the millisecond before its expiry and
// a clock 60 s behind the minter's, never 61 s.
func TestTicketExpiryAndSkew(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	rev := e.rev()
	ctx := context.Background()
	edgeKey, _, _, _ := e.keys()

	ot, tok := e.mustMint(e.via(), e.owner, b)
	if want := e.now.Add(edge.MaxTicketLife).UnixMilli(); ot.Expires != want {
		t.Fatalf("expires %d, want now+24h %d", ot.Expires, want)
	}
	exp := time.UnixMilli(ot.Expires)
	for _, c := range []struct {
		name string
		at   time.Time
		ok   bool
	}{
		{"1 ms before the expiry", exp.Add(-time.Millisecond), true},
		{"at the expiry", exp, false},
		{"after the expiry", exp.Add(time.Second), false},
		{"verifier 60 s behind", e.now.Add(-edge.MaxClockSkew), true},
		{"verifier 60 s and 1 ms behind", e.now.Add(-edge.MaxClockSkew - time.Millisecond), false},
	} {
		if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, rev, c.at); (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok=%v", c.name, err, c.ok)
		}
	}

	// A share ending past a day does not stretch the ticket.
	far := e.now.Add(72 * time.Hour).UnixMilli()
	if _, err := e.acc.Share(ctx, access.Actor{UserID: e.owner.UserID}, access.ShareInput{
		Kind: access.KindLibrary, ResourceID: lib, GranteeID: e.viewer.UserID, Action: access.View, ExpiresAt: far,
	}); err != nil {
		t.Fatal(err)
	}
	if ot, _ := e.mustMint(e.via(), e.viewer, b); ot.Expires != e.now.Add(edge.MaxTicketLife).UnixMilli() {
		t.Errorf("72 h share: expires %d", ot.Expires)
	}
	// A share one second from its end: a ticket of exactly that life.
	e.now = time.UnixMilli(far).Add(-time.Second)
	if ot, _ := e.mustMint(e.via(), e.viewer, b); ot.Expires != far {
		t.Errorf("share ending in 1 s: expires %d, want %d", ot.Expires, far)
	}
	e.now = time.UnixMilli(far)
	if _, err := e.mint(e.via(), e.viewer, b); err != ErrNoTicket {
		t.Errorf("share ended: %v", err)
	}
}

// TestTicketRevisionMoves: a transfer of the library (an access change
// that is not a revoke) makes the old owner's ticket stale and refuses
// their next mint; signing out changes no revision, only the session check.
func TestTicketRevisionMoves(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	edgeKey, _, _, _ := e.keys()
	_, tok := e.mustMint(e.via(), e.owner, b)

	before := e.rev()
	delete(e.sess, e.owner.SessionID)
	if _, err := e.mint(e.via(), e.owner, b); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("signed out: %v", err)
	}
	if e.rev() != before {
		t.Error("a sign-out moved the access revision")
	}
	e.sess[e.owner.SessionID] = true

	if err := e.acc.TransferLibrary(context.Background(), access.Actor{UserID: e.viewer.UserID, IsAdmin: true}, lib, e.viewer.UserID); err != nil {
		t.Fatal(err)
	}
	if e.rev() <= before {
		t.Fatal("the transfer left the revision")
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, edgeA, e.rev(), e.now); err == nil {
		t.Error("the old owner's ticket verifies after the transfer")
	}
	if _, err := e.mint(e.via(), e.owner, b); err != ErrNoTicket {
		t.Errorf("old owner's mint: %v", err)
	}
	if _, err := e.mint(e.via(), e.viewer, b); err != nil {
		t.Errorf("new owner's mint: %v", err)
	}
}

// TestTicketNeverLogged: no mint, refused or not, leaves a token, a URL
// or the blob's plan in the log.
func TestTicketNeverLogged(t *testing.T) {
	e := newTixEnv(t)
	lib := e.lib("movies", "vault")
	b := e.blob(lib, blobs.Original, blobs.Committed, false)
	dmg := e.blob(lib, blobs.Original, blobs.Committed, true)
	e.policy(placeVideo(lib, edge.ObjectsOriginals))
	var secrets []string
	for _, ctx := range []context.Context{e.via(), context.Background()} {
		ot, tok := e.mustMint(ctx, e.owner, b)
		secrets = append(secrets, tok, ot.URL)
		e.mint(ctx, e.owner, dmg)
		e.mint(ctx, e.viewer, b)
	}
	e.noSecretLogged(secrets...)
	if strings.Contains(e.logs.String(), "/o/v1/") {
		t.Error("a ticket URL was logged")
	}
}
