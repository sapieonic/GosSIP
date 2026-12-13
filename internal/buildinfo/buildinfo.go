// Package buildinfo resolves the version a binary reports: in GET /v1/health, on every log
// line, in gossip_build_info{version} and as the OTel resource's service.version.
//
// Releases are tagged vX.Y.Z on main (README, "Commits and releases"). The Makefile and
// deploy/Dockerfile stamp `git describe --tags` into main.version with -ldflags; that
// value wins. A binary built without the flag (`go build`, `go install`) falls back to the
// version the Go toolchain records from the git checkout: the tag (`v1.0.0`), a
// pseudo-version for a commit after it, `+dirty` for uncommitted changes. Without either
// (a build outside a git checkout) it stays "dev".
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Dev is the version of a build that has neither a stamped nor a recorded version.
const Dev = "dev"

// Version returns stamped (the -ldflags "-X main.version=…" value) unless it is empty or
// Dev, else the module version the toolchain recorded, else Dev.
func Version(stamped string) string {
	return resolve(stamped, debug.ReadBuildInfo)
}

func resolve(stamped string, read func() (*debug.BuildInfo, bool)) string {
	if s := strings.TrimSpace(stamped); s != "" && s != Dev {
		return s
	}
	if bi, ok := read(); ok && bi != nil {
		// "(devel)" is what the toolchain records when it has no version (no VCS data, or
		// -buildvcs=false); "" in test binaries.
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return Dev
}
