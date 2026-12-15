//go:build !race

package scan

// ttRace is true when the test binary is built with the race detector.
const ttRace = false
