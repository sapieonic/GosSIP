package rtp

import (
	"net/netip"
	"slices"
	"time"
)

// Latching defaults (PA-4).
const (
	DefaultLearnWindow = 5 * time.Second
	DefaultProbation   = 4
	// DefaultReplaceSilence is how long the latched source must have been
	// silent before a probation candidate may replace it.
	DefaultReplaceSilence = 200 * time.Millisecond
	// minProbationGap is the least spacing between probation packets that
	// still counts as a believable pace (Asterisk uses about 9 ms for 20 ms
	// audio). A burst faster than this restarts the probation.
	minProbationGap = 5 * time.Millisecond
)

// Latcher decides which source address may feed a stream: strict symmetric
// latching with probation (PA-4, ADR 0023).
//
//   - Nothing is accepted before SetRemote (early media is dropped).
//   - Sources whose IP fails Allowed are never accepted, never latched and
//     never a send target; neither is an SDP address failing it.
//   - SetRemote opens a learning window (5 s). Inside it, a packet from the
//     exact SDP address is latched at once. Once the exact SDP address has
//     latched, no other source can replace it until SetRemote names a
//     different address.
//   - Any other source is a candidate only if its IP is trusted: the SDP
//     address's IP (another port: the NAT case) or one of the sources
//     SetRemote names (the trunk's signalling and pinned addresses). Other
//     sources are never latched, whether or not anything has latched yet.
//   - A candidate must first send Probation packets with consecutive
//     sequence numbers, the same SSRC and a believable pace. If a source is
//     already latched, the candidate may only replace it after the latched
//     source has been silent for Silence (200 ms), and any packet from the
//     latched source cancels the candidate entirely; so does a packet from
//     a third source.
//   - After the window, only the latched source is accepted. If nothing was
//     latched during the window, learning stays open for trusted candidates
//     only, until the first one latches, and closes right after.
//   - A later SetRemote (re-INVITE that moved media) re-opens learning; the
//     current source stays accepted until replaced.
//
// It is not safe for concurrent use.
type Latcher struct {
	Window    time.Duration // 0 means DefaultLearnWindow
	Probation int           // 0 means DefaultProbation
	Silence   time.Duration // 0 means DefaultReplaceSilence
	// Allowed is the address policy for sources and the SDP address. nil
	// allows every address; Stream always sets it.
	Allowed func(netip.Addr) bool

	sdp       netip.AddrPort
	sdpOK     bool         // the SDP address is usable: specified and allowed
	sources   []netip.Addr // trusted candidate IPs besides the SDP IP (SetRemote)
	hasRemote bool
	latched   netip.AddrPort
	isLatched bool
	lastSeen  time.Time // last packet from the latched source
	windowEnd time.Time
	learning  bool

	cand      netip.AddrPort
	candSSRC  uint32
	candSeq   uint16
	candCount int
	candLast  time.Time
}

// SetRemote sets the SDP address of the peer and the other IPs media may
// come from (sources: the trunk's signalling and pinned addresses; port
// free), and (re)opens learning. It reports whether the SDP address passed
// the policy; an unspecified address (c=0.0.0.0 hold) counts as passing, as
// nothing is ever sent to it.
func (l *Latcher) SetRemote(sdp netip.AddrPort, sources []netip.Addr, now time.Time) (allowed bool) {
	l.sdp, l.hasRemote = normAddrPort(sdp), true
	l.SetSources(sources)
	a := l.sdp.Addr()
	specified := a.IsValid() && !a.IsUnspecified() && l.sdp.Port() != 0
	allowed = !specified || l.allowed(a)
	l.sdpOK = specified && allowed
	l.learning = true
	l.windowEnd = now.Add(l.window())
	l.candCount = 0
	return allowed
}

// SetSources replaces the trusted candidate IPs without re-opening learning.
func (l *Latcher) SetSources(sources []netip.Addr) {
	l.sources = l.sources[:0]
	for _, a := range sources {
		if a.IsValid() {
			l.sources = append(l.sources, a.Unmap())
		}
	}
}

// trusted reports whether a source IP may become a latching candidate.
func (l *Latcher) trusted(a netip.Addr) bool {
	if l.sdpOK && a == l.sdp.Addr() {
		return true
	}
	return slices.Contains(l.sources, a)
}

func (l *Latcher) allowed(a netip.Addr) bool {
	return l.Allowed == nil || l.Allowed(a)
}

func (l *Latcher) window() time.Duration {
	if l.Window > 0 {
		return l.Window
	}
	return DefaultLearnWindow
}

func (l *Latcher) probation() int {
	if l.Probation > 0 {
		return l.Probation
	}
	return DefaultProbation
}

func (l *Latcher) silence() time.Duration {
	if l.Silence > 0 {
		return l.Silence
	}
	return DefaultReplaceSilence
}

// sdpLocked reports whether the exact SDP address is the latched source:
// then nothing else may replace it for this remote.
func (l *Latcher) sdpLocked() bool {
	return l.isLatched && l.sdpOK && l.latched == l.sdp
}

// Accept reports whether a packet from src may be used. valid says whether
// the packet looks like our media (known payload type, sane size); invalid
// packets never latch a new source.
func (l *Latcher) Accept(src netip.AddrPort, ssrc uint32, seq uint16, valid bool, now time.Time) bool {
	return l.accept(src, ssrc, seq, valid, false, now)
}

// AcceptExact is Accept for a packet that may latch only from the exact SDP
// address, never through probation: comfort noise (RFC 3389) from a peer that
// silence-suppresses from its first packet. It counts for liveness like a
// first audio packet would, and a CN-only source elsewhere stays unlatched.
func (l *Latcher) AcceptExact(src netip.AddrPort, now time.Time) bool {
	return l.accept(src, 0, 0, true, true, now)
}

func (l *Latcher) accept(src netip.AddrPort, ssrc uint32, seq uint16, valid, exactOnly bool, now time.Time) bool {
	if !l.hasRemote {
		return false
	}
	src = normAddrPort(src)
	if l.learning && !now.Before(l.windowEnd) && l.isLatched {
		l.learning = false
	}
	if l.isLatched && src == l.latched {
		l.lastSeen = now
		l.candCount = 0 // the current source is alive: cancel any candidate
		return true
	}
	if !l.learning || !valid || l.sdpLocked() || !l.allowed(src.Addr()) {
		return false
	}
	if l.sdpOK && src == l.sdp {
		l.latch(src, now)
		return true
	}
	if exactOnly || !l.trusted(src.Addr()) {
		return false
	}
	if l.candCount > 0 && src == l.cand && ssrc == l.candSSRC && seq == l.candSeq+1 && now.Sub(l.candLast) >= minProbationGap {
		l.candCount++
	} else {
		l.cand, l.candSSRC, l.candCount = src, ssrc, 1
	}
	l.candSeq, l.candLast = seq, now
	if l.candCount < l.probation() {
		return false
	}
	if l.isLatched && now.Sub(l.lastSeen) < l.silence() {
		// The current source spoke too recently; keep the candidate's
		// count so it latches once the current source has gone quiet.
		return false
	}
	l.latch(src, now)
	return true
}

func (l *Latcher) latch(src netip.AddrPort, now time.Time) {
	l.latched, l.isLatched = src, true
	l.lastSeen = now
	l.candCount = 0
	if !now.Before(l.windowEnd) {
		l.learning = false
	}
}

// Target returns where to send RTP: the latched source, else the SDP
// address. ok is false before SetRemote, while the SDP address is
// unspecified (c=0.0.0.0) or refused by the policy and nothing is latched.
func (l *Latcher) Target() (netip.AddrPort, bool) {
	if l.isLatched {
		return l.latched, true
	}
	if !l.hasRemote || !l.sdpOK {
		return netip.AddrPort{}, false
	}
	return l.sdp, true
}

// Latched returns the latched source, if any.
func (l *Latcher) Latched() (netip.AddrPort, bool) { return l.latched, l.isLatched }

// Learning reports whether the learning window is open.
func (l *Latcher) Learning(now time.Time) bool {
	if l.learning && !now.Before(l.windowEnd) && l.isLatched {
		l.learning = false
	}
	return l.learning
}

func normAddrPort(a netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
}
