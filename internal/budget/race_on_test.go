//go:build race

package budget

// raceOn: the race detector makes every move ten times slower, so the exhaustive search goes less deep; the
// races themselves are the job of the tests with real goroutines (race_test.go).
const raceOn = true
