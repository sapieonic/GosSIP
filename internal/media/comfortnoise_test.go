package media

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
)

// rawRTPPacket builds an RTP packet (version 2, no extensions).
func rawRTPPacket(pt uint8, seq uint16, ts, ssrc uint32, payload []byte) []byte {
	b := make([]byte, 12+len(payload))
	b[0] = 0x80
	b[1] = pt
	binary.BigEndian.PutUint16(b[2:], seq)
	binary.BigEndian.PutUint32(b[4:], ts)
	binary.BigEndian.PutUint32(b[8:], ssrc)
	copy(b[12:], payload)
	return b
}

// TestBridgeComfortNoiseIsNotMediaTimeout (readiness review S2): a trunk with silence
// suppression sends a burst of speech, then only comfort noise (RFC 3389, PT 13) while
// the callee is quiet. The call outlives NoRTPTimeout several times over, the consumer
// hears silence (never the CN payload) during the quiet spell, and the timer still fires
// once the trunk goes fully silent.
func TestBridgeComfortNoiseIsNotMediaTimeout(t *testing.T) {
	const noRTP = 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	trunk, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = trunk.Close() }()
	ours := newLoopbackStream(t)
	ours.SetRemote(rtp.Remote{Addr: trunk.LocalAddr().(*net.UDPAddr).AddrPort(), PT: 8, Encoding: rtp.ALaw, DTMFPT: 101})
	to := net.UDPAddrFromAddrPort(ours.LocalAddr())

	consumer := newFakeConsumer()
	tap := &recTap{}
	b := NewBridge(ours, consumer, tap, BridgeConfig{NoRTPTimeout: noRTP, CheckInterval: 50 * time.Millisecond})
	runErr := make(chan error, 1)
	go func() { runErr <- b.Run(ctx) }()
	ours.Start()

	var seq uint16
	var ts uint32
	send := func(pt uint8, payload []byte) {
		seq++
		ts += rtp.FrameSamples
		if _, err := trunk.WriteToUDP(rawRTPPacket(pt, seq, ts, 0x5eed, payload), to); err != nil {
			t.Fatal(err)
		}
	}
	speech := filled(0x2a)
	for range 25 { // 0.5 s of speech
		send(8, speech[:])
		time.Sleep(rtp.FrameDuration)
	}
	// 5 x NoRTPTimeout of comfort noise, an update every 100 ms (a real trunk sends one
	// every few seconds against a 30 s timer), with a noise level a decoder would take for
	// audio if it were played as A-law.
	quietFrom := len(consumer.media())
	quiet := time.Now().Add(5 * noRTP)
	for time.Now().Before(quiet) {
		send(rtp.PayloadTypeCN, []byte{0x2a})
		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-runErr:
			t.Fatalf("call ended during comfort noise: %v", err)
		default:
		}
	}
	media := consumer.media()
	if len(media)-quietFrom < 50 {
		t.Fatalf("the consumer got %d frames during the quiet spell", len(media)-quietFrom)
	}
	silence := rtp.SilenceFrame()
	for i, m := range media[quietFrom+10:] { // after the jitter buffer has played the speech out
		if string(m.Payload) != string(silence[:]) {
			t.Fatalf("frame %d of the quiet spell is not silence: % x", i, m.Payload[:8])
		}
	}

	// Fully silent trunk: the no-RTP timer fires.
	select {
	case err := <-runErr:
		if !errors.Is(err, ErrMediaTimeout) {
			t.Fatalf("Run = %v, want ErrMediaTimeout", err)
		}
	case <-time.After(10 * noRTP):
		t.Fatal("no media timeout once the trunk went silent")
	}
}

// TestBridgeComfortNoiseFromAnswerIsNotMediaTimeout: a peer that silence-suppresses
// from its first packet (muted caller, IVR waiting) sends only comfort noise from
// the answer on, never a G.711 frame. Comfort noise from the SDP address latches
// it, so the call is not ended media_timeout.
func TestBridgeComfortNoiseFromAnswerIsNotMediaTimeout(t *testing.T) {
	const noRTP = 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	trunk, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = trunk.Close() }()
	ours := newLoopbackStream(t)
	ours.SetRemote(rtp.Remote{Addr: trunk.LocalAddr().(*net.UDPAddr).AddrPort(), PT: 8, Encoding: rtp.ALaw, DTMFPT: 101})
	to := net.UDPAddrFromAddrPort(ours.LocalAddr())

	b := NewBridge(ours, newFakeConsumer(), &recTap{}, BridgeConfig{NoRTPTimeout: noRTP, CheckInterval: 50 * time.Millisecond})
	runErr := make(chan error, 1)
	go func() { runErr <- b.Run(ctx) }()
	ours.Start()

	var seq uint16
	quiet := time.Now().Add(4 * noRTP)
	for time.Now().Before(quiet) {
		seq++
		if _, err := trunk.WriteToUDP(rawRTPPacket(rtp.PayloadTypeCN, seq, uint32(seq)*rtp.FrameSamples, 0x5eed, []byte{0x2a}), to); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-runErr:
			t.Fatalf("call of comfort noise only ended: %v", err)
		default:
		}
	}
	if last := ours.LastRTP(); last.IsZero() || time.Since(last) > noRTP {
		t.Fatalf("LastRTP %v after comfort noise from the SDP address", last)
	}
}
