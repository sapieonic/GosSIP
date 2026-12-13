//go:build !unix

package telemetry

// maxFDs is not available on this platform.
func maxFDs() (uint64, bool) { return 0, false }
