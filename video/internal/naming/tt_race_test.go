//go:build race

package naming

// ttSlow scales wall-clock limits: the race detector slows code severalfold.
const ttSlow = 10
