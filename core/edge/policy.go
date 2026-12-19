// Package edge is the contract between the core and its edge node: the
// policy document, the object ticket, the search pass and the table that
// tells which service a request belongs to. It does no I/O and uses only
// the standard library, so the core and the edge read every byte the same
// way. Byte layouts are in README.md.
package edge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Service is one MediaVault service as the edge policy names it.
type Service string

// The services. Web has no objects and no search index.
const (
	Video      Service = "video"
	Music      Service = "music"
	Audiobooks Service = "audiobooks"
	Podcasts   Service = "podcasts"
	Web        Service = "web"
)

// Services lists every service in a fixed order.
var Services = []Service{Video, Music, Audiobooks, Podcasts, Web}

// Policy values, spelled as in the specs.
const (
	ModeOff   = "off"
	ModePass  = "pass"
	ModeServe = "serve"

	OnMissFetch = "fetch"
	OnMissDeny  = "deny"

	SearchEdge = "edge"
	SearchCore = "core"
	SearchOff  = "off"

	IndexAll    = "all"
	IndexPlaced = "placed"

	UploadPass = "pass"
	UploadOff  = "off"

	ArtworkAll      = "all"
	ArtworkPlaced   = "placed"
	ArtworkOnDemand = "on_demand"
	ArtworkOff      = "off"

	ScopeLibrary    = "library"
	ScopeCollection = "collection"
	ScopeItem       = "item"

	TierCold = "cold"
	TierHot  = "hot"

	ObjectsOriginals = "originals"
	ObjectsAll       = "all"
)

// MaxPlacements bounds the placements of one policy.
const MaxPlacements = 1000

// MaxPolicyBytes bounds a policy document. The largest legal policy
// (every service with every member and the largest numbers, 1000
// placements with the longest values) is about 175 KB written compactly
// and about 233 KB indented by two spaces; the next power of two above
// both is 256 KiB. DecodePolicy refuses a longer input before parsing
// it, and a handler reads at most this many bytes plus one.
const MaxPolicyBytes = 256 << 10

// Policy is one edge's policy document (EdgePolicy in core/api/edge.yaml
// and core.yaml; the JSON names are the specs').
type Policy struct {
	Revision   int64           `json:"revision"`
	Services   ServicePolicies `json:"services"`
	Hot        TierLimit       `json:"hot"`
	Cold       TierLimit       `json:"cold"`
	Placements []Placement     `json:"placements"`
	PurgeSeq   int64           `json:"purge_seq"`
}

// ServicePolicies has one optional member per service: a missing one is
// off. Named members, not a map, as the specs say.
type ServicePolicies struct {
	Video      *ServicePolicy `json:"video,omitempty"`
	Music      *ServicePolicy `json:"music,omitempty"`
	Audiobooks *ServicePolicy `json:"audiobooks,omitempty"`
	Podcasts   *ServicePolicy `json:"podcasts,omitempty"`
	Web        *ServicePolicy `json:"web,omitempty"`
}

// ServicePolicy is how one service behaves through the edge. Empty
// strings and zero numbers are absent members, which take their defaults
// (Policy.Service fills them in). Web takes only Mode.
type ServicePolicy struct {
	Mode        string `json:"mode"`
	OnMiss      string `json:"on_miss,omitempty"`
	Search      string `json:"search,omitempty"`
	Index       string `json:"index,omitempty"`
	IndexSeq    int64  `json:"index_seq,omitempty"`
	Upload      string `json:"upload,omitempty"`
	Artwork     string `json:"artwork,omitempty"`
	HotMaxBytes int64  `json:"hot_max_bytes,omitempty"`
}

// TierLimit is a tier's size limit; 0 holds nothing in it.
type TierLimit struct {
	MaxBytes int64 `json:"max_bytes"`
}

// Placement asks the edge to hold objects ahead of requests.
type Placement struct {
	ID      string  `json:"id"`
	Service Service `json:"service"`
	Scope   string  `json:"scope"`
	RefID   string  `json:"ref_id"`
	Tier    string  `json:"tier"`
	Objects string  `json:"objects"`
}

// Default is the policy of an edge that has none: every service off.
func Default() Policy {
	return Policy{Placements: []Placement{}}
}

// member returns the service's member, nil when absent or unknown.
func (s *ServicePolicies) member(sv Service) **ServicePolicy {
	switch sv {
	case Video:
		return &s.Video
	case Music:
		return &s.Music
	case Audiobooks:
		return &s.Audiobooks
	case Podcasts:
		return &s.Podcasts
	case Web:
		return &s.Web
	}
	return nil
}

// Member is the service's stored member, nil when absent or unknown: an
// edit changes it in place, defaults left unset.
func (s *ServicePolicies) Member(sv Service) *ServicePolicy {
	m := s.member(sv)
	if m == nil {
		return nil
	}
	return *m
}

// Service returns the service's policy with every default filled in; a
// missing or unknown service is off.
func (p Policy) Service(sv Service) ServicePolicy {
	m := p.Services.member(sv)
	if m == nil || *m == nil || (*m).Mode == ModeOff || (*m).Mode == "" {
		return ServicePolicy{Mode: ModeOff}
	}
	sp := **m
	if sv == Web {
		return ServicePolicy{Mode: sp.Mode}
	}
	if sp.Search == "" {
		sp.Search = SearchCore
	}
	if sp.Search == SearchEdge && sp.Index == "" {
		sp.Index = IndexAll
	}
	if sp.Upload == "" && sv != Podcasts {
		sp.Upload = UploadPass
	}
	if sp.Mode == ModeServe {
		if sp.OnMiss == "" {
			sp.OnMiss = OnMissFetch
		}
		if sp.Artwork == "" {
			sp.Artwork = ArtworkPlaced
		}
	}
	return sp
}

// Mode is the service's mode: off, pass or serve.
func (p Policy) Mode(sv Service) string { return p.Service(sv).Mode }

// Available reports whether the service is reachable through the edge.
func (p Policy) Available(sv Service) bool { return p.Mode(sv) != ModeOff }

// SearchAt is where the service's search lives through the edge: edge
// (only under serve: Validate refuses it otherwise), core or off. A
// service that is off, and web, have no search there.
func (p Policy) SearchAt(sv Service) string {
	sp := p.Service(sv)
	if sp.Mode == ModeOff || sv == Web {
		return SearchOff
	}
	return sp.Search
}

// Problem is one thing wrong with a policy, naming its field by JSON path.
type Problem struct {
	Field   string
	Message string
}

// ValidationError lists every problem of a policy at once.
type ValidationError struct {
	Problems []Problem
}

func (e *ValidationError) Error() string {
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		lines[i] = p.Field + ": " + p.Message
	}
	return "edge policy:\n" + strings.Join(lines, "\n")
}

// DecodePolicy reads a policy strictly and validates it. Member names
// must be exact, each member appears once, every value has the specs'
// type and nothing follows the document; a miss is a *ValidationError
// whose problems name their JSON paths, like Validate's.
func DecodePolicy(b []byte) (Policy, error) {
	if len(b) > MaxPolicyBytes {
		return Policy{}, errors.New("edge policy: longer than MaxPolicyBytes")
	}
	ps, err := shapeProblems(b)
	if err != nil {
		return Policy{}, fmt.Errorf("edge policy: %w", err)
	}
	if len(ps) > 0 {
		return Policy{}, &ValidationError{Problems: ps}
	}
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Policy{}, fmt.Errorf("edge policy: %w", err)
	}
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// Validate reports every problem of the policy, or nil.
func (p Policy) Validate() error {
	var ps problemList
	bad := func(field, format string, args ...any) {
		ps.add(field, fmt.Sprintf(format, args...))
	}
	if p.Revision < 0 {
		bad("revision", "must not be negative")
	}
	if p.PurgeSeq < 0 {
		bad("purge_seq", "must not be negative")
	}
	if p.Hot.MaxBytes < 0 {
		bad("hot.max_bytes", "must not be negative")
	}
	if p.Cold.MaxBytes < 0 {
		bad("cold.max_bytes", "must not be negative")
	}
	for _, sv := range Services {
		m := *p.Services.member(sv)
		if m == nil {
			continue
		}
		f := "services." + string(sv) + "."
		if sv == Web {
			if !oneOf(m.Mode, ModeOff, ModePass) {
				bad(f+"mode", "must be off or pass")
			}
			if *m != (ServicePolicy{Mode: m.Mode}) {
				bad(f[:len(f)-1], "web takes only mode")
			}
			continue
		}
		switch m.Mode {
		case ModeOff:
			if *m != (ServicePolicy{Mode: ModeOff}) {
				bad(f[:len(f)-1], "an off service takes only mode")
			}
			continue
		case ModePass, ModeServe:
		default:
			bad(f+"mode", "must be off, pass or serve")
			continue
		}
		serveOnly := func(name string, set bool) {
			if set && m.Mode != ModeServe {
				bad(f+name, "applies only under serve")
			}
		}
		serveOnly("on_miss", m.OnMiss != "")
		serveOnly("artwork", m.Artwork != "")
		serveOnly("hot_max_bytes", m.HotMaxBytes != 0)
		if m.OnMiss != "" && !oneOf(m.OnMiss, OnMissFetch, OnMissDeny) {
			bad(f+"on_miss", "must be fetch or deny")
		}
		if m.Search != "" && !oneOf(m.Search, SearchEdge, SearchCore, SearchOff) {
			bad(f+"search", "must be edge, core or off")
		}
		// Pass leaves nothing of the service on the edge, so neither an
		// index nor the passes that search it.
		if m.Search == SearchEdge && m.Mode != ModeServe {
			bad(f+"search", "edge applies only under serve")
		}
		if m.Index != "" {
			if !oneOf(m.Index, IndexAll, IndexPlaced) {
				bad(f+"index", "must be all or placed")
			}
			if m.Search != SearchEdge {
				bad(f+"index", "applies only with search: edge")
			}
		}
		if m.IndexSeq < 0 {
			bad(f+"index_seq", "must not be negative")
		}
		if m.Upload != "" {
			if !oneOf(m.Upload, UploadPass, UploadOff) {
				bad(f+"upload", "must be pass or off")
			}
			if sv == Podcasts {
				bad(f+"upload", "podcasts are feeds and take no uploads")
			}
		}
		if m.Artwork != "" && !oneOf(m.Artwork, ArtworkAll, ArtworkPlaced, ArtworkOnDemand, ArtworkOff) {
			bad(f+"artwork", "must be all, placed, on_demand or off")
		}
		if m.HotMaxBytes < 0 {
			bad(f+"hot_max_bytes", "must not be negative")
		} else if m.HotMaxBytes > p.Hot.MaxBytes && p.Hot.MaxBytes >= 0 {
			bad(f+"hot_max_bytes", "must not exceed hot.max_bytes")
		}
	}
	if p.Placements == nil {
		bad("placements", "is required (an empty list for none)")
	}
	placements := p.Placements
	if len(placements) > MaxPlacements {
		// Past the limit nothing is checked: one problem for the list.
		bad("placements", "at most %d", MaxPlacements)
		placements = nil
	}
	ids := map[string]bool{}
	type target struct{ service, scope, ref, tier string }
	targets := map[target]bool{}
	for i, pl := range placements {
		f := fmt.Sprintf("placements[%d].", i)
		if !ValidUUID(pl.ID) {
			bad(f+"id", "must be a lower-case UUID")
		} else if ids[pl.ID] {
			bad(f+"id", "repeats another placement's id")
		}
		ids[pl.ID] = true
		if !oneOf(string(pl.Service), string(Video), string(Music), string(Audiobooks), string(Podcasts)) {
			bad(f+"service", "must be video, music, audiobooks or podcasts")
		}
		if !oneOf(pl.Scope, ScopeLibrary, ScopeCollection, ScopeItem) {
			bad(f+"scope", "must be library, collection or item")
		}
		if !ValidUUID(pl.RefID) {
			bad(f+"ref_id", "must be a lower-case UUID")
		}
		if !oneOf(pl.Tier, TierCold, TierHot) {
			bad(f+"tier", "must be cold or hot")
		}
		if !oneOf(pl.Objects, ObjectsOriginals, ObjectsAll) {
			bad(f+"objects", "must be originals or all")
		}
		t := target{string(pl.Service), pl.Scope, pl.RefID, pl.Tier}
		if targets[t] {
			bad(f[:len(f)-1], "places the same thing in the same tier as another placement")
		}
		targets[t] = true
	}
	if l := ps.done(); len(l) > 0 {
		return &ValidationError{Problems: l}
	}
	return nil
}

// libraryKinds are the core library kinds of each service with objects.
var libraryKinds = map[Service][]string{
	Video:      {"movies", "shows", "youtube"},
	Music:      {"music"},
	Audiobooks: {"audiobooks"},
	Podcasts:   {"podcasts"},
}

// LibraryKinds are the library kinds ("movies", "music", ...) that belong
// to the service; none for web.
func LibraryKinds(sv Service) []string { return libraryKinds[sv] }

// ServiceOfLibraryKind is the service a library kind belongs to, "" for
// an unknown kind.
func ServiceOfLibraryKind(kind string) Service {
	for sv, kinds := range libraryKinds {
		for _, k := range kinds {
			if k == kind {
				return sv
			}
		}
	}
	return ""
}
