//go:build race

package library_test

// raceOn is true under -race, where SQLite (modernc) is ~30x slower: the heavy
// randomized tests then run a sample of their cases.
const raceOn = true
