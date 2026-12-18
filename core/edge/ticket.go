package edge

import (
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// Object tickets. A ticket names one blob, one sign-in session, a service,
// an expiry, the access revision it was minted under and an audience (the
// core, or one edge), and carries two MACs: the edge MAC, which the
// audience edge can check with its ticket key, and the core MAC, which
// only the core can make or check, so an edge cannot forge a fetch from
// the core. A core-audience ticket fills both with core-only keys (the
// caller passes two keys derived under different labels). The layout is
// in README.md.
//
// Minting (the core's job, not this package's): the expiry is the
// earliest of the ticket lifetime setting (at most MaxTicketLife), the
// end of the sign-in session and the expiry of the share that allowed
// the access; the access revision is core/access's global revision at
// the time.
//
// Verifying: an expiry up to MaxTicketLife plus MaxClockSkew ahead of
// the verifier's clock is accepted. Every failure is ErrInvalid, the
// same for a malformed, forged, expired or other audience's ticket, so
// the object route answers one uniform 404. A ticket minted under an access revision older than
// the verifier's current one is refused (a revoked share stops working at
// once; the client asks the core again); one minted under a newer
// revision than the verifier knows is accepted (an edge that has not
// synced yet).

// MaxTicketLife bounds a ticket's expiry from now when it is minted.
const MaxTicketLife = 24 * time.Hour

// MaxClockSkew is how far a verifier's clock may be behind the minting
// core's: a verifier accepts an expiry up to the allowed life plus this
// ahead of its own clock, so a core a little ahead of its edge does not
// make fresh tickets and passes invalid there. The encoders keep the
// plain life. The core tells the edge its time in every policy answer
// and the edge reports the difference.
const MaxClockSkew = 60 * time.Second

// TicketLen is a ticket's length in bytes; its text form is TicketTextLen
// characters of unpadded base64url.
const (
	TicketLen     = 82
	TicketTextLen = 110
)

const (
	ticketVersion = 1
	audienceEdge  = 0x80 // in byte 1, above the service code
	ticketBody    = 50   // the bytes both MACs cover
)

// ErrInvalid is every verification failure.
var ErrInvalid = errors.New("edge: invalid")

// Ticket is a ticket's content.
type Ticket struct {
	Service Service
	Blob    string // blob id (UUID)
	Session string // sign-in session id (UUID)
	// Edge is the audience edge's id; empty means the core.
	Edge           string
	Expires        int64 // unix milliseconds
	AccessRevision uint64
}

// serviceCode is a service's byte in tickets and passes; web has none.
func serviceCode(s Service) (byte, bool) {
	switch s {
	case Video:
		return 1, true
	case Music:
		return 2, true
	case Audiobooks:
		return 3, true
	case Podcasts:
		return 4, true
	}
	return 0, false
}

func serviceOf(c byte) (Service, bool) {
	for _, s := range Services {
		if sc, ok := serviceCode(s); ok && sc == c {
			return s, true
		}
	}
	return "", false
}

// audienceID is the 16 bytes both MACs bind as the audience: the edge's
// id, or zeros for the core. It is not sent; each verifier supplies it.
func audienceID(edge string) ([16]byte, bool) {
	if edge == "" {
		return [16]byte{}, true
	}
	return parseUUID(edge)
}

// EncodeTicket makes a ticket. edgeMACKey is the audience edge's ticket
// key, or for a core-audience ticket the core's second ticket key;
// coreMACKey is the core's ticket key. It refuses an expiry not in
// (now, now+MaxTicketLife]; the session's and the share's ends are the
// caller's to apply first.
func EncodeTicket(t Ticket, edgeMACKey, coreMACKey vault.Key, now time.Time) (string, error) {
	sc, ok := serviceCode(t.Service)
	blob, okB := parseUUID(t.Blob)
	sess, okS := parseUUID(t.Session)
	aud, okA := audienceID(t.Edge)
	switch {
	case !ok:
		return "", errors.New("edge: ticket service has no objects")
	case !okB || !okS || !okA:
		return "", errors.New("edge: ticket ids must be lower-case UUIDs")
	case t.Expires <= now.UnixMilli() || t.Expires > now.Add(MaxTicketLife).UnixMilli():
		return "", errors.New("edge: ticket expiry must be within 24 hours from now")
	}
	var b [TicketLen]byte
	b[0] = ticketVersion
	b[1] = sc
	if t.Edge != "" {
		b[1] |= audienceEdge
	}
	copy(b[2:18], blob[:])
	copy(b[18:34], sess[:])
	binary.BigEndian.PutUint64(b[34:42], uint64(t.Expires))
	binary.BigEndian.PutUint64(b[42:50], t.AccessRevision)
	em, okE := mac(edgeMACKey, labelTicketEdgeMAC, b[:ticketBody], aud[:])
	cm, okC := mac(coreMACKey, labelTicketCoreMAC, b[:ticketBody], aud[:])
	if !okE || !okC {
		return "", errors.New("edge: ticket keys are missing")
	}
	copy(b[50:66], em[:])
	copy(b[66:82], cm[:])
	return b64.EncodeToString(b[:]), nil
}

// parseTicket checks the shape and reads the content; the MACs are not
// checked yet.
func parseTicket(s string) (b [TicketLen]byte, t Ticket, ok bool) {
	raw, ok := decodeB64(s, TicketLen, TicketLen)
	if !ok {
		return b, t, false
	}
	b = [TicketLen]byte(raw)
	if b[0] != ticketVersion {
		return b, t, false
	}
	svc, okS := serviceOf(b[1] &^ audienceEdge)
	t = Ticket{
		Service:        svc,
		Blob:           formatUUID([16]byte(b[2:18])),
		Session:        formatUUID([16]byte(b[18:34])),
		Expires:        int64(binary.BigEndian.Uint64(b[34:42])),
		AccessRevision: binary.BigEndian.Uint64(b[42:50]),
	}
	return b, t, okS
}

// checkTicket runs every check and only then decides, so a failure takes
// about as long whichever check failed.
func checkTicket(s string, edgeID string, wantEdgeAudience bool, edgeMACKey vault.Key, coreMACKey *vault.Key, accessRevision uint64, now time.Time) (Ticket, error) {
	b, t, ok := parseTicket(s)
	aud, okA := audienceID(edgeID)
	ok = ok && okA && (b[1]&audienceEdge != 0) == wantEdgeAudience
	em, okE := mac(edgeMACKey, labelTicketEdgeMAC, b[:ticketBody], aud[:])
	ok = ok && okE
	macOK := subtle.ConstantTimeCompare(em[:], b[50:66])
	if coreMACKey != nil {
		cm, okC := mac(*coreMACKey, labelTicketCoreMAC, b[:ticketBody], aud[:])
		ok = ok && okC
		macOK &= subtle.ConstantTimeCompare(cm[:], b[66:82])
	}
	ms := now.UnixMilli()
	ok = ok && macOK == 1 && t.Expires > ms && t.Expires <= now.Add(MaxTicketLife+MaxClockSkew).UnixMilli() &&
		t.AccessRevision >= accessRevision
	if !ok {
		return Ticket{}, ErrInvalid
	}
	t.Edge = edgeID
	return t, nil
}

// VerifyEdge is the edge's check of a ticket for edge edgeID with its
// ticket key: shape, edge MAC, audience, expiry (allowing MaxClockSkew)
// and access revision. It
// never needs the core's key, so it cannot check the core MAC.
func VerifyEdge(s string, edgeKey vault.Key, edgeID string, accessRevision uint64, now time.Time) (Ticket, error) {
	if edgeID == "" {
		return Ticket{}, ErrInvalid
	}
	return checkTicket(s, edgeID, true, edgeKey, nil, accessRevision, now)
}

// VerifyCore is the core's check of both MACs. With edgeID empty it
// checks a core-audience ticket (the object route on the core;
// edgeMACKey is then the core's second ticket key); with an edge's id it
// checks that edge's ticket at a miss-fetch the edge forwarded
// (edgeMACKey is then that edge's ticket key).
func VerifyCore(s string, edgeMACKey, coreMACKey vault.Key, edgeID string, accessRevision uint64, now time.Time) (Ticket, error) {
	return checkTicket(s, edgeID, edgeID != "", edgeMACKey, &coreMACKey, accessRevision, now)
}
