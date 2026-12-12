//go:build testportal

// Package testportal holds the test portal's end-to-end tests (docs/test-portal-design.md
// §9.2 and §9.3). They build the edge (./cmd/gossip), the portal (./cmd/gossip-testportal)
// and the simulated trunk (./test/simtrunk/cmd/gossip-simtrunk), run the three as processes
// on loopback with free ports, and drive the portal over HTTP the way a person would: a
// cookie jar, CSRF tokens read from the HTML, forms posted.
//
//	go test -tags testportal -count=1 -v ./test/testportal/     (make testportal-e2e)
//
// TestBrowser runs the Playwright specs in browser/ against a stack of its own; it skips
// without node and playwright unless GOSSIP_TESTPORTAL_REQUIRE_BROWSER=1. With
// GOSSIP_TESTPORTAL_SCREENSHOTS=<dir> the specs save a screenshot of each main page there.
//
// The simulated trunk binds 127.0.0.2 (on macOS first: sudo ifconfig lo0 alias 127.0.0.2).
// GOSSIP_TESTPORTAL_LOG=1 copies every process's output into the test log.
package testportal
