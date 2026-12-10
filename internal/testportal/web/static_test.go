package web

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// TestVendoredHTMXPinned pins the vendored htmx. Source:
// https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.4.tgz, file package/dist/htmx.min.js
// (licence: package/LICENSE, Zero-Clause BSD, kept as htmx-2.0.4.LICENSE). To upgrade,
// replace both files from the new tarball, rename them, and update this hash and the
// layout's script tag.
func TestVendoredHTMXPinned(t *testing.T) {
	const want = "e209dda5c8235479f3166defc7750e1dbcd5a5c1808b7792fc2e6733768fb447"
	b, err := files.ReadFile("static/vendor/htmx-2.0.4.min.js")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("htmx-2.0.4.min.js sha256 = %s, want %s", got, want)
	}
	if _, err := files.ReadFile("static/vendor/htmx-2.0.4.LICENSE"); err != nil {
		t.Fatal(err)
	}
}
