package web

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// testNow is the fixed clock of fakeDeps.
var testNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// fakeDeps returns Deps built from the fakes of every package, for handler tests of every
// area. Change fields (or reach the fakes through the returned values' types) as needed.
func fakeDeps() Deps {
	cfg := config.ForTest()
	e := &edge.Fake{}
	st := model.NewFakeStore()
	return Deps{
		Cfg:     cfg,
		Auth:    auth.FakeManager{},
		Audit:   &auth.FakeAuditor{},
		Edge:    e,
		Store:   st,
		Repush:  repush.NewFake(e, st),
		Media:   media.NewFakeSessions(cfg.MediaURLPrefix),
		Clips:   &media.FakeClips{},
		Checks:  &checks.Book{},
		Clock:   func() time.Time { return testNow },
		Version: "test",
	}
}

// newTestServer builds a Server from d, failing the test on error.
func newTestServer(t *testing.T, d Deps) *Server {
	t.Helper()
	s, err := NewServer(d)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
