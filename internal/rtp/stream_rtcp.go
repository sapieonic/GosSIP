package rtp

import (
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/pion/rtcp"
)

func (s *Stream) readRTCP() {
	defer s.wg.Done()
	defer s.recoverLoop("rtcp_reader")
	buf := make([]byte, readBuf)
	for {
		n, src, err := s.rtcpConn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if s.closed() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.handleRTCP(buf[:n], src, s.clock.Now())
	}
}

// handleRTCP accepts RTCP only from the latched peer's IP and only about
// the source we receive (PA-4 rule 6). The port our RTCP goes to is learnt
// only from an SR or RR whose sender is the latched source's SSRC. It never
// panics on any input.
func (s *Stream) handleRTCP(b []byte, src netip.AddrPort, now time.Time) {
	pkts, err := rtcp.Unmarshal(b)
	if err != nil {
		return
	}
	src = normAddrPort(src)
	s.mu.Lock()
	defer s.mu.Unlock()
	latched, ok := s.latch.Latched()
	if !ok || latched.Addr() != src.Addr() || !s.cfg.RemoteAllowed(src.Addr()) {
		return
	}
	remoteSSRC, haveSSRC := s.rs.SSRC()
	s.stats.RTCPIn++
	for _, p := range pkts {
		switch p := p.(type) {
		case *rtcp.SenderReport:
			if !haveSSRC || p.SSRC != remoteSSRC {
				continue
			}
			s.rtcpPeer = src
			s.rs.NoteSR(p.NTPTime, now)
			s.readReports(p.Reports, now)
		case *rtcp.ReceiverReport:
			if !haveSSRC || p.SSRC != remoteSSRC {
				continue
			}
			s.rtcpPeer = src
			s.readReports(p.Reports, now)
		}
	}
}

func (s *Stream) readReports(reports []rtcp.ReceptionReport, now time.Time) {
	for _, rr := range reports {
		if rr.SSRC == s.pk.SSRC {
			s.stats.Remote = readReport(rr, now)
		}
	}
}

// sendRTCP sends a compound SR+SDES (or SR+BYE when closing) to the peer's
// RTCP address: where its RTCP comes from, else its RTP port + 1.
func (s *Stream) sendRTCP(bye bool) {
	now := s.clock.Now()
	var (
		target netip.AddrPort
		pkts   []rtcp.Packet
	)
	s.locked(func() {
		target = s.rtcpPeer
		if !target.IsValid() {
			rtpTarget, ok := s.latch.Target()
			if !ok || rtpTarget.Port() == 65535 {
				return
			}
			target = netip.AddrPortFrom(rtpTarget.Addr(), rtpTarget.Port()+1)
		}
		sr := &rtcp.SenderReport{
			SSRC:        s.pk.SSRC,
			NTPTime:     NTPTime(now),
			RTPTime:     s.pk.TS,
			PacketCount: uint32(s.stats.PacketsOut),
			OctetCount:  uint32(s.stats.OctetsOut),
		}
		if rep, ok := s.rs.Report(now); ok {
			sr.Reports = []rtcp.ReceptionReport{rep}
		}
		pkts = []rtcp.Packet{sr, rtcp.NewCNAMESourceDescription(s.pk.SSRC, s.cfg.CNAME)}
		if bye {
			pkts = append(pkts, &rtcp.Goodbye{Sources: []uint32{s.pk.SSRC}})
		}
	})
	if pkts == nil {
		return
	}

	raw, err := rtcp.Marshal(pkts)
	if err != nil || s.rtcpConn == nil {
		return
	}
	if _, err := s.rtcpConn.WriteToUDPAddrPort(raw, target); err != nil {
		return
	}
	s.locked(func() { s.stats.RTCPOut++ })
}
