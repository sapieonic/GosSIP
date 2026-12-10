package rtp

import (
	"math"
	"time"

	"github.com/pion/rtcp"
)

// RTCPInterval is how often we send a sender report.
const RTCPInterval = 5 * time.Second

const (
	maxDropout  = 3000
	maxMisorder = 100
	seqMod      = 1 << 16
)

// ReceiverStats keeps the RFC 3550 appendix A.1 and A.8 reception state for
// one source: extended sequence numbers, cumulative loss, fraction lost per
// report interval and interarrival jitter. It is not safe for concurrent use.
type ReceiverStats struct {
	ssrc    uint32
	init    bool
	maxSeq  uint16
	cycles  uint32
	baseSeq uint32
	badSeq  uint32

	received      uint64
	expectedPrior uint64
	receivedPrior uint64

	epoch       time.Time
	transit     uint32 // arrival minus RTP timestamp, modulo 2^32 (RFC 3550 A.8)
	haveTransit bool
	jitter      float64 // in timestamp units

	lsr   uint32    // middle 32 bits of the last SR's NTP time
	lsrAt time.Time // when it arrived
}

// Update accounts one packet. useForJitter is false for packets whose
// timestamp does not follow the sampling clock (RFC 4733 events repeat the
// event start timestamp).
func (r *ReceiverStats) Update(ssrc uint32, seq uint16, ts uint32, arrival time.Time, useForJitter bool) {
	if !r.init || ssrc != r.ssrc {
		r.reset(ssrc, seq, arrival)
	}
	delta := seq - r.maxSeq
	switch {
	case delta < maxDropout:
		if seq < r.maxSeq {
			r.cycles += seqMod
		}
		r.maxSeq = seq
	case delta <= seqMod-maxMisorder:
		// A very large jump: restart if the next packet confirms it.
		if uint32(seq) == r.badSeq {
			r.reset(ssrc, seq, arrival)
		} else {
			r.badSeq = (uint32(seq) + 1) & (seqMod - 1)
			return
		}
	default:
		// Duplicate or reordered packet: counted, no state change.
	}
	r.received++

	if !useForJitter {
		return
	}
	arr := int64(arrival.Sub(r.epoch) * SampleRate / time.Second)
	// Modular arithmetic: the timestamp (and the arrival clock truncated to 32 bits) may
	// wrap; the difference of two transits is small and signed.
	transit := uint32(arr) - ts
	if r.haveTransit {
		d := int64(int32(transit - r.transit))
		if d < 0 {
			d = -d
		}
		r.jitter += (float64(d) - r.jitter) / 16
	}
	r.transit, r.haveTransit = transit, true
}

func (r *ReceiverStats) reset(ssrc uint32, seq uint16, arrival time.Time) {
	*r = ReceiverStats{
		ssrc: ssrc, init: true, maxSeq: seq, baseSeq: uint32(seq),
		badSeq: seqMod + 1, epoch: arrival, lsr: r.lsr, lsrAt: r.lsrAt,
	}
}

func (r *ReceiverStats) extendedMax() uint64 { return uint64(r.cycles) + uint64(r.maxSeq) }

// Expected returns the number of packets expected so far.
func (r *ReceiverStats) Expected() uint64 {
	if !r.init {
		return 0
	}
	return r.extendedMax() - uint64(r.baseSeq) + 1
}

// Lost returns the cumulative number of packets lost (negative with
// duplicates, as RFC 3550 allows).
func (r *ReceiverStats) Lost() int64 {
	return int64(r.Expected()) - int64(r.received)
}

// Received returns the number of packets counted.
func (r *ReceiverStats) Received() uint64 { return r.received }

// Jitter returns the interarrival jitter.
func (r *ReceiverStats) Jitter() time.Duration {
	return time.Duration(r.jitter * float64(time.Second) / SampleRate)
}

// SSRC returns the source being tracked and whether there is one.
func (r *ReceiverStats) SSRC() (uint32, bool) { return r.ssrc, r.init }

// NoteSR records a sender report from the source (for LSR/DLSR).
func (r *ReceiverStats) NoteSR(ntp uint64, at time.Time) {
	r.lsr, r.lsrAt = uint32(ntp>>16), at
}

// Report builds the reception report block for an RTCP SR or RR and starts
// a new interval for the fraction lost.
func (r *ReceiverStats) Report(now time.Time) (rtcp.ReceptionReport, bool) {
	if !r.init {
		return rtcp.ReceptionReport{}, false
	}
	expected := r.Expected()
	expInt := expected - r.expectedPrior
	recInt := r.received - r.receivedPrior
	r.expectedPrior, r.receivedPrior = expected, r.received
	var fraction uint8
	if expInt > 0 && expInt > recInt {
		fraction = uint8((expInt - recInt) << 8 / expInt)
	}
	lost := r.Lost()
	lost = min(max(lost, -(1<<23)), 1<<23-1)
	rep := rtcp.ReceptionReport{
		SSRC:               r.ssrc,
		FractionLost:       fraction,
		TotalLost:          uint32(lost) & 0xFFFFFF,
		LastSequenceNumber: uint32(r.extendedMax()),
		Jitter:             uint32(math.Min(r.jitter, math.MaxUint32)),
	}
	if !r.lsrAt.IsZero() {
		rep.LastSenderReport = r.lsr
		rep.Delay = uint32(now.Sub(r.lsrAt) * 65536 / time.Second)
	}
	return rep, true
}

// ntpEpochOffset is the number of seconds from 1900 to 1970.
const ntpEpochOffset = 2208988800

// NTPTime converts t to the 64-bit NTP format.
func NTPTime(t time.Time) uint64 {
	secs := uint64(t.Unix()) + ntpEpochOffset
	frac := uint64(t.Nanosecond()) << 32 / uint64(time.Second)
	return secs<<32 | frac
}

// ntpMiddle returns the middle 32 bits of the NTP time of t (LSR format).
func ntpMiddle(t time.Time) uint32 { return uint32(NTPTime(t) >> 16) }

// RemoteReport is what the peer told us about our stream in its RTCP.
type RemoteReport struct {
	FractionLost float64
	TotalLost    int64
	Jitter       time.Duration
	RTT          time.Duration
	At           time.Time
}

// readReport interprets a reception report block about our stream.
func readReport(rr rtcp.ReceptionReport, now time.Time) RemoteReport {
	lost := int64(rr.TotalLost & 0xFFFFFF)
	if lost&0x800000 != 0 {
		lost -= 1 << 24
	}
	out := RemoteReport{
		FractionLost: float64(rr.FractionLost) / 256,
		TotalLost:    lost,
		Jitter:       time.Duration(float64(rr.Jitter) * float64(time.Second) / SampleRate),
		At:           now,
	}
	if rr.LastSenderReport != 0 {
		rtt := ntpMiddle(now) - rr.LastSenderReport - rr.Delay // modulo 2^32
		if rtt < 65536*10 {
			out.RTT = time.Duration(rtt) * time.Second / 65536
		}
	}
	return out
}
