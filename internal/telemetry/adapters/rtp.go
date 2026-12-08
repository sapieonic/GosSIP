package adapters

import (
	"sync"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// RTPReporter turns successive cumulative rtp.Stats snapshots of one stream
// into metric increments. Call Report periodically (for example every few
// seconds) and once at call end. It is safe for concurrent use.
type RTPReporter struct {
	m        *telemetry.Metrics
	consumer string

	mu   sync.Mutex
	last rtp.Stats
}

// NewRTPReporter returns a reporter for one stream of consumer.
func NewRTPReporter(m *telemetry.Metrics, consumer core.ConsumerID) *RTPReporter {
	return &RTPReporter{m: m, consumer: string(consumer)}
}

// Report records the change since the previous snapshot and one jitter
// sample. Counters that went backwards (rtp.Stats.Lost restarts when the
// source changes) are re-baselined without recording.
func (r *RTPReporter) Report(s rtp.Stats) {
	r.mu.Lock()
	prev := r.last
	r.last = s
	r.mu.Unlock()

	c := r.consumer
	r.m.RTPPackets(c, udelta(s.PacketsIn, prev.PacketsIn), udelta(s.PacketsOut, prev.PacketsOut))
	if s.Lost > prev.Lost {
		r.m.RTPLost(c, s.Lost-prev.Lost)
	}
	r.m.RTPForeignDrops(c, udelta(s.ForeignDrops, prev.ForeignDrops))
	r.m.RTPInvalidDrops(c, udelta(s.InvalidDrops, prev.InvalidDrops))
	r.m.RTPUnderruns(c, udelta(s.Underruns, prev.Underruns))
	if s.PacketsIn > prev.PacketsIn {
		r.m.RTPJitter(c, s.Jitter.Seconds())
	}
}

func udelta(now, before uint64) int64 {
	if now <= before {
		return 0
	}
	return int64(now - before)
}
