package adapters

import (
	"sync"
	"time"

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
	trunk    string

	mu        sync.Mutex
	last      rtp.Stats
	maxJitter time.Duration
}

// NewRTPReporter returns a reporter for one stream of consumer on trunk (the
// trunk id, a bounded label: see sip_rtp_packets_received_total).
func NewRTPReporter(m *telemetry.Metrics, consumer core.ConsumerID, trunk string) *RTPReporter {
	return &RTPReporter{m: m, consumer: string(consumer), trunk: trunk}
}

// Report records the change since the previous snapshot and one jitter
// sample. Counters that went backwards (rtp.Stats.Lost restarts when the
// source changes) are re-baselined without recording.
func (r *RTPReporter) Report(s rtp.Stats) {
	r.mu.Lock()
	prev := r.last
	r.last = s
	if s.PacketsIn > prev.PacketsIn {
		r.maxJitter = max(r.maxJitter, s.Jitter)
	}
	r.mu.Unlock()

	c, t := r.consumer, r.trunk
	r.m.RTPPackets(c, t, udelta(s.PacketsIn, prev.PacketsIn), udelta(s.PacketsOut, prev.PacketsOut))
	if s.Lost > prev.Lost {
		r.m.RTPLost(c, t, s.Lost-prev.Lost)
	}
	r.m.RTPForeignDrops(c, udelta(s.ForeignDrops, prev.ForeignDrops))
	r.m.RTPDTMFForeignSSRCDrops(c, udelta(s.DTMFForeignSSRCDrops, prev.DTMFForeignSSRCDrops))
	r.m.RTPInvalidDrops(c, udelta(s.InvalidDrops, prev.InvalidDrops))
	r.m.RTPUnderruns(c, udelta(s.Underruns, prev.Underruns))
	if s.PacketsIn > prev.PacketsIn {
		r.m.RTPJitter(c, t, s.Jitter.Seconds())
	}
}

func udelta(now, before uint64) int64 {
	if now <= before {
		return 0
	}
	return int64(now - before)
}

// MaxJitter returns the largest jitter of the samples recorded so far (0 with
// none), for the call's media summary (sip_call_rtp_max_jitter_seconds).
func (r *RTPReporter) MaxJitter() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxJitter
}
