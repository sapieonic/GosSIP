package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	info := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{Main: debug.Module{Version: v}}, true }
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, tc := range []struct {
		name, stamped string
		read          func() (*debug.BuildInfo, bool)
		want          string
	}{
		{"stamped wins", "v1.2.3", info("v9.9.9"), "v1.2.3"},
		{"stamped describe output", "v1.2.3-4-g02a831b-dirty", info("v9.9.9"), "v1.2.3-4-g02a831b-dirty"},
		{"stamped is trimmed", " v1.2.3\n", none, "v1.2.3"},
		{"dev falls back to the toolchain's tag", Dev, info("v1.0.0"), "v1.0.0"},
		{"empty falls back to a pseudo-version", "", info("v1.0.1-0.20261213153642-02a831b933a7+dirty"), "v1.0.1-0.20261213153642-02a831b933a7+dirty"},
		{"no VCS data", Dev, info("(devel)"), Dev},
		{"test binary", Dev, info(""), Dev},
		{"no build info", "", none, Dev},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolve(tc.stamped, tc.read); got != tc.want {
				t.Fatalf("resolve(%q) = %q, want %q", tc.stamped, got, tc.want)
			}
		})
	}
}

// Version reads the real build info: in a test binary the main module has no version, so
// an unstamped build is Dev and a stamped one keeps its value.
func TestVersion(t *testing.T) {
	if got := Version("v1.2.3"); got != "v1.2.3" {
		t.Fatalf("Version(v1.2.3) = %q", got)
	}
	if got := Version(Dev); got != Dev {
		t.Fatalf("Version(dev) = %q, want %q in a test binary", got, Dev)
	}
}
