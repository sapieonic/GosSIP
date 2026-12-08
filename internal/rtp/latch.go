package rtp

import (
	"net/netip"
	"time"
)

// Latching defaults (PA-4).
const (
	DefaultLearnWindow = 5 * time.Second
	DefaultProbation   = 4
	// minProbationGap is the least spacing between probation packets that
	// still counts as a believable pace (Asterisk uses about 9 ms for 20 ms
	// audio). A burst faster than this restarts the probation.
	minProbationGap = 5 * time.Millisecond
)

// Latcher decides which source address may feed a stream: strict symmetric
// latching with probation (PA-4).
//
//   - Nothing is accepted before SetRemote (early media is dropped).
//   - SetRemote opens a learning window (5 s). Inside it, a packet from the
//     exact SDP address is latched at once; any other source must first send
//     Probation packets with consecutive sequence numbers, the same SSRC and
//     a believable pace, and any other source interleaving resets its count.
//   - After the window, only the latched source is accepted. If nothing was
//     latched during the window, learning stays open until the first source
//     latches and closes right after.
//   - A later SetRemote (re-INVITE that moved media) re-opens learning; the
//     current source stays accepted until replaced.
//
// It is not safe for concurrent use.
type Latcher struct {
	Window    time.Duration // 0 means DefaultLearnWindow
	Probation int           // 0 means DefaultProbation

	sdp       netip.AddrPort
	hasRemote bool
	latched   netip.AddrPort
	isLatched bool
	windowEnd time.Time
	learning  bool

	cand      netip.AddrPort
	candSSRC  uint32
	candSeq   uint16
	candCount int
	candLast  time.Time
}

// SetRemote sets the SDP address of the peer and (re)opens learning.
func (l *Latcher) SetRemote(sdp netip.AddrPort, now time.Time) {
	l.sdp, l.hasRemote = normAddrPort(sdp), true
	l.learning = true
	l.windowEnd = now.Add(l.window())
	l.candCount = 0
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

// Accept reports whether a packet from src may be used. valid says whether
// the packet looks like our media (known payload type, sane size); invalid
// packets never latch a new source.
func (l *Latcher) Accept(src netip.AddrPort, ssrc uint32, seq uint16, valid bool, now time.Time) bool {
	if !l.hasRemote {
		return false
	}
	src = normAddrPort(src)
	if l.learning && !now.Before(l.windowEnd) && l.isLatched {
		l.learning = false
	}
	if l.isLatched && src == l.latched {
		if l.learning && src != l.cand {
			l.candCount = 0 // the current source interleaves: reset the candidate
		}
		return true
	}
	if !l.learning || !valid {
		return false
	}
	if src == l.sdp && l.sdp.Addr().IsValid() && !l.sdp.Addr().IsUnspecified() {
		l.latch(src, now)
		return true
	}
	if l.candCount > 0 && src == l.cand && ssrc == l.candSSRC && seq == l.candSeq+1 && now.Sub(l.candLast) >= minProbationGap {
		l.candCount++
	} else {
		l.cand, l.candSSRC, l.candCount = src, ssrc, 1
	}
	l.candSeq, l.candLast = seq, now
	if l.candCount >= l.probation() {
		l.latch(src, now)
		return true
	}
	return false
}

func (l *Latcher) latch(src netip.AddrPort, now time.Time) {
	l.latched, l.isLatched = src, true
	l.candCount = 0
	if !now.Before(l.windowEnd) {
		l.learning = false
	}
}

// Target returns where to send RTP: the latched source, else the SDP
// address. ok is false before SetRemote or while the SDP address is
// unspecified (c=0.0.0.0) and nothing is latched.
func (l *Latcher) Target() (netip.AddrPort, bool) {
	if l.isLatched {
		return l.latched, true
	}
	if !l.hasRemote || !l.sdp.Addr().IsValid() || l.sdp.Addr().IsUnspecified() || l.sdp.Port() == 0 {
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
