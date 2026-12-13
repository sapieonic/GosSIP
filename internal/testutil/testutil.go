// Package testutil holds helpers shared by the tests of several packages. Only test
// files import it.
package testutil

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
)

// Buffer is a bytes.Buffer safe for concurrent writers, such as a log sink shared by a
// test and the goroutines it starts.
type Buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

// String returns what was written so far.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// CountPanics counts the panics of component contained during the test, through the
// process-wide counter (core.SetPanicCounter, sip_panics_total), and removes the counter
// when the test ends. Tests that use it must not run in parallel with each other.
func CountPanics(t testing.TB, component string) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	core.SetPanicCounter(func(c string) {
		if c == component {
			n.Add(1)
		}
	})
	t.Cleanup(func() { core.SetPanicCounter(nil) })
	return &n
}
