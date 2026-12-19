package edge

import "context"

type viaKey struct{}

// WithVia marks ctx as a request that came in through the edge. Only the
// core's HTTP host calls it, once per request, after checking that the mark
// came from a trusted proxy; the edge policy reads it with Via.
func WithVia(ctx context.Context) context.Context {
	return context.WithValue(ctx, viaKey{}, true)
}

// Via reports whether the request of ctx came in through the edge.
func Via(ctx context.Context) bool {
	v, _ := ctx.Value(viaKey{}).(bool)
	return v
}
