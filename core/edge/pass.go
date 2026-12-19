package edge

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// Search passes. A pass lets an app search one service on one edge for
// one sign-in session without the edge reading a token: the core makes it
// for that edge (MAC'd under the edge's ticket key, with a label of its
// own, so a ticket never verifies as a pass or the reverse) and it
// carries the user's view scope. The layout is in README.md.
//
// Minting (the core's job): the expiry is the earlier of PassLife from now
// and the earliest expiry of a share in the scope; the access revision is
// core/access's global revision at the time. A scope of more than
// MaxPassIDs ids is not minted (ErrPassTooLarge); the core refuses that
// user's pass rather than search for them, so the edge's answers and the
// core's never differ by who asked where.
//
// Verifying: an expiry up to PassLife plus MaxClockSkew ahead of the
// edge's clock is accepted. Every failure is ErrInvalid. A pass minted
// under an access revision older than the edge's current one is refused
// like an expired one (the app asks the core for a new pass, which drops
// a revoked share); one minted under a newer revision is accepted.

// PassLife is how long a pass lives at most.
const PassLife = 5 * time.Minute

// MaxPassIDs is the most library and title ids a pass holds together;
// MaxPassBytes and MaxPassTextLen follow from it.
const (
	MaxPassIDs     = 1000
	MaxPassBytes   = passFixed + 16*MaxPassIDs
	MaxPassTextLen = (MaxPassBytes*8 + 5) / 6
)

const (
	passVersion  = 1
	passFixed    = 39 + MACSize // header plus MAC
	flagAllLibs  = 0x01
	passHeadSize = 39
)

// ErrPassTooLarge is a scope too large for a pass.
var ErrPassTooLarge = errors.New("edge: the scope is too large for a search pass")

// Scope is what a pass lets its holder see: every library of the service
// (AllLibraries), or the listed libraries and, from other libraries, the
// listed titles (title-level shares). Ids are lower-case UUIDs; a decoded
// scope has them sorted, without repeats. It matches shared/search's
// scopes: AllLibraries is Scopes.All, Libraries are Scopes.IDs, Titles
// the title ids a document's title must be among when its library is not.
type Scope struct {
	AllLibraries bool
	Libraries    []string
	Titles       []string
}

// Pass is a pass's content.
type Pass struct {
	Service        Service
	Session        string // sign-in session id
	Expires        int64  // unix milliseconds
	AccessRevision uint64
	Scope          Scope
}

// sortedIDs parses ids and sorts them; repeats are dropped.
func sortedIDs(ids []string) ([][16]byte, bool) {
	out := make([][16]byte, 0, len(ids))
	for _, s := range ids {
		u, ok := parseUUID(s)
		if !ok {
			return nil, false
		}
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(out), true
}

// EncodePass makes a pass for edge edgeID with that edge's ticket key. It
// refuses an expiry not in (now, now+PassLife] and a scope that does not
// fit (ErrPassTooLarge).
func EncodePass(p Pass, edgeKey vault.Key, edgeID string, now time.Time) (string, error) {
	sc, okSv := serviceCode(p.Service)
	sess, okS := parseUUID(p.Session)
	aud, okE := parseUUID(edgeID)
	libs, okL := sortedIDs(p.Scope.Libraries)
	titles, okT := sortedIDs(p.Scope.Titles)
	switch {
	case !okSv:
		return "", errors.New("edge: pass service has no search index")
	case !okS || !okE || !okL || !okT:
		return "", errors.New("edge: pass ids must be lower-case UUIDs")
	case p.Expires <= now.UnixMilli() || p.Expires > now.Add(PassLife).UnixMilli():
		return "", errors.New("edge: pass expiry must be within 5 minutes from now")
	case p.Scope.AllLibraries && (len(libs) > 0 || len(titles) > 0):
		return "", errors.New("edge: a pass for every library lists no ids")
	case len(libs)+len(titles) > MaxPassIDs:
		return "", ErrPassTooLarge
	}
	b := make([]byte, passHeadSize, passFixed+16*(len(libs)+len(titles)))
	b[0], b[1] = passVersion, sc
	if p.Scope.AllLibraries {
		b[2] = flagAllLibs
	}
	copy(b[3:19], sess[:])
	binary.BigEndian.PutUint64(b[19:27], uint64(p.Expires))
	binary.BigEndian.PutUint64(b[27:35], p.AccessRevision)
	binary.BigEndian.PutUint16(b[35:37], uint16(len(libs)))
	binary.BigEndian.PutUint16(b[37:39], uint16(len(titles)))
	for _, u := range libs {
		b = append(b, u[:]...)
	}
	for _, u := range titles {
		b = append(b, u[:]...)
	}
	m, ok := mac(edgeKey, labelSearchPassMAC, b, aud[:])
	if !ok {
		return "", errors.New("edge: pass key is missing")
	}
	b = append(b, m[:]...)
	return b64.EncodeToString(b), nil
}

// readIDs reads n ids, which must be strictly ascending (one encoding per
// scope, so no two passes differ only in order).
func readIDs(b []byte, n int) ([]string, bool) {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		u := b[16*i : 16*i+16]
		if i > 0 && bytes.Compare(b[16*(i-1):16*i], u) >= 0 {
			return nil, false
		}
		out = append(out, formatUUID([16]byte(u)))
	}
	return out, true
}

// VerifyPass is the edge's check of a pass for service on edge edgeID with
// its ticket key: shape, MAC, service, expiry (allowing MaxClockSkew) and
// access revision. It
// returns the pass's content, scope included.
func VerifyPass(s string, edgeKey vault.Key, edgeID string, service Service, accessRevision uint64, now time.Time) (Pass, error) {
	aud, okE := parseUUID(edgeID)
	wantSvc, okSv := serviceCode(service)
	b, okB := decodeB64(s, passFixed, MaxPassBytes)
	if !okB || !okE || !okSv {
		return Pass{}, ErrInvalid
	}
	body := b[:len(b)-MACSize]
	m, okK := mac(edgeKey, labelSearchPassMAC, body, aud[:])
	macOK := okK && subtle.ConstantTimeCompare(m[:], b[len(body):]) == 1
	nl, nt := int(binary.BigEndian.Uint16(b[35:37])), int(binary.BigEndian.Uint16(b[37:39]))
	if !macOK || b[0] != passVersion || b[1] != wantSvc || b[2]&^flagAllLibs != 0 || len(body) != passHeadSize+16*(nl+nt) {
		return Pass{}, ErrInvalid
	}
	libs, okL := readIDs(body[passHeadSize:], nl)
	titles, okT := readIDs(body[passHeadSize+16*nl:], nt)
	p := Pass{
		Service:        service,
		Session:        formatUUID([16]byte(b[3:19])),
		Expires:        int64(binary.BigEndian.Uint64(b[19:27])),
		AccessRevision: binary.BigEndian.Uint64(b[27:35]),
		Scope:          Scope{AllLibraries: b[2]&flagAllLibs != 0, Libraries: libs, Titles: titles},
	}
	ms := now.UnixMilli()
	if !okL || !okT || (p.Scope.AllLibraries && nl+nt > 0) ||
		p.Expires <= ms || p.Expires > now.Add(PassLife+MaxClockSkew).UnixMilli() || p.AccessRevision < accessRevision {
		return Pass{}, ErrInvalid
	}
	return p, nil
}
