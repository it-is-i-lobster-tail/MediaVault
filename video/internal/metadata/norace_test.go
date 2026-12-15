//go:build !race

package metadata

// raceSlowdown scales wall-clock bounds under the race detector.
const raceSlowdown = 1
