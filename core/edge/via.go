package edge

import "context"

type viaKey struct{}

type entryKey struct{}

// WithVia marks ctx as a request that came in through the edge. Only the
// core's HTTP host and its edge gate call it, after checking that the mark
// came from a trusted proxy; the edge policy reads it with Via.
func WithVia(ctx context.Context) context.Context {
	return context.WithValue(ctx, viaKey{}, true)
}

// Via reports whether the request of ctx came in through the edge.
func Via(ctx context.Context) bool {
	v, _ := ctx.Value(viaKey{}).(bool)
	return v
}

// Entry is what the edge offers at its entry point: the active edge's
// id (the audience of the tickets made for requests through it), policy
// and objects origin (where its tickets and search live).
type Entry struct {
	ID        string
	Policy    Policy
	ObjectURL string
}

// WithEntry puts the entry a request came through on ctx. The core's edge
// gate sets it, once, on every request it lets through the edge.
func WithEntry(ctx context.Context, e Entry) context.Context {
	return context.WithValue(ctx, entryKey{}, &e)
}

// EntryOf returns the entry of a request that came through the edge.
// False for a direct request, and for one that came through the edge
// without passing the gate, which must be treated as offering nothing.
func EntryOf(ctx context.Context) (Entry, bool) {
	if !Via(ctx) {
		return Entry{}, false
	}
	e, ok := ctx.Value(entryKey{}).(*Entry)
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// ServiceAvailable reports whether the request of ctx may see the
// service: always directly; through the edge only when the entry's
// policy does not switch it off. A request through the edge with no entry
// sees nothing. Routes that span services (ClassAudioShared) filter their
// rows with it before they count, page or make cursors.
func ServiceAvailable(ctx context.Context, sv Service) bool {
	if !Via(ctx) {
		return true
	}
	e, ok := EntryOf(ctx)
	return ok && e.Policy.Available(sv)
}

// MayCoreStream reports whether the request of ctx may be answered with
// a core_stream delivery (a native file streamed from the core's own
// name). Never through the edge: there a native item is reachable only
// as a placed, committed object. Every answer that could offer
// core_stream asks this first.
func MayCoreStream(ctx context.Context) bool { return !Via(ctx) }
