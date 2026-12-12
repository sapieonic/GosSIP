//go:build unix

package telemetry

import "syscall"

// maxFDs returns the soft limit on open file descriptors (RLIMIT_NOFILE).
func maxFDs() (uint64, bool) {
	var l syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		return 0, false
	}
	return l.Cur, true
}
