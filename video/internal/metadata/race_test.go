//go:build race

package metadata

// raceSlowdown scales wall-clock bounds: the race detector slows parsing
// tenfold and more, and on a small CI runner shared with the other
// packages' tests a 0.3 s parse has taken a minute. None of that says
// anything about the parser's complexity, which is what the bounds guard:
// a quadratic parser would still take far longer.
const raceSlowdown = 40
