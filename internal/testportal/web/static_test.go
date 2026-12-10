package web

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/auth"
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

// TestPollsUnderPollPrefix: every element that polls on a timer polls a path under
// auth.PollPrefix, which the session manager does not count as activity (so an unattended
// tab still reaches the idle timeout).
func TestPollsUnderPollPrefix(t *testing.T) {
	poll := regexp.MustCompile(`<[^>]*hx-trigger="every [^"]*"[^>]*>`)
	get := regexp.MustCompile(`hx-get="([^"]*)"`)
	n := 0
	err := fs.WalkDir(files, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		for _, tag := range poll.FindAllString(string(b), -1) {
			n++
			m := get.FindStringSubmatch(tag)
			if m == nil || !strings.HasPrefix(m[1], auth.PollPrefix) {
				t.Errorf("%s: a timer poll outside %s: %s", p, auth.PollPrefix, tag)
			}
		}
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("walk: %v, %d polls", err, n)
	}
}
