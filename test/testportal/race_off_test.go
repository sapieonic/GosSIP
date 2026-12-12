//go:build testportal && !race

package testportal

// raceEnabled is true when the test binary is built with -race: the binaries the tests
// start are then built with -race too (buildBinaries).
const raceEnabled = false
