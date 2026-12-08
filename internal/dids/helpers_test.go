package dids

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

const (
	agency    core.ConsumerID = "agency"
	voiceCore core.ConsumerID = "voice-core"
)

var t0 = time.Date(2026, 12, 8, 10, 14, 10, 0, time.UTC)

// fakeTrunks knows a fixed set of trunks.
type fakeTrunks map[core.TrunkKey]bool

func (f fakeTrunks) Get(c core.ConsumerID, id string) (trunks.Trunk, bool) {
	if f[core.TrunkKey{Consumer: c, ID: id}] {
		return trunks.Trunk{Consumer: c, ID: id}, true
	}
	return trunks.Trunk{}, false
}

type fakeClips []string

func (f fakeClips) ClipExists(id string) bool {
	for _, c := range f {
		if c == id {
			return true
		}
	}
	return false
}

// manualNow is a settable clock.
type manualNow struct {
	mu sync.Mutex
	t  time.Time
}

func (m *manualNow) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.t
}

func (m *manualNow) Set(t time.Time) {
	m.mu.Lock()
	m.t = t
	m.mu.Unlock()
}

// putCounts records OnPut calls.
type putCounts struct {
	mu sync.Mutex
	n  map[core.ConsumerID]map[PutResult]int
}

func (p *putCounts) record(c core.ConsumerID, r PutResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == nil {
		p.n = map[core.ConsumerID]map[PutResult]int{}
	}
	if p.n[c] == nil {
		p.n[c] = map[PutResult]int{}
	}
	p.n[c][r]++
}

func (p *putCounts) get(c core.ConsumerID, r PutResult) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n[c][r]
}

// newTestTable has trunks agency/main, agency/backup, voice-core/main and
// voice-core/airtel-pri-1, and the clip busy-hi-en.
func newTestTable(t *testing.T) (*Table, *manualNow, *putCounts) {
	t.Helper()
	clock := &manualNow{t: t0}
	counts := &putCounts{}
	tbl := New(Config{
		Trunks: fakeTrunks{
			{Consumer: agency, ID: "main"}:            true,
			{Consumer: agency, ID: "backup"}:          true,
			{Consumer: voiceCore, ID: "main"}:         true,
			{Consumer: voiceCore, ID: "airtel-pri-1"}: true,
		},
		Clips:  fakeClips{"busy-hi-en"},
		OnPut:  counts.record,
		Now:    clock.Now,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return tbl, clock, counts
}

func ptr[T any](v T) *T { return &v }
