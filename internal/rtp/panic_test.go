package rtp

import (
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// panicClock is a fakeClock whose Now panics once after it is armed: the stream calls it
// on every received RTP and RTCP packet, so arming it makes the next read panic.
type panicClock struct {
	*fakeClock
	armed atomic.Bool
}

func (c *panicClock) Now() time.Time {
	if c.armed.CompareAndSwap(true, false) {
		panic("injected panic in the RTP reader")
	}
	return c.fakeClock.Now()
}

// panicSource is a FrameSource that panics in the pacer.
type panicSource struct{}

func (panicSource) NextFrame() (Frame, bool) { panic("injected panic in the pacer") }

// expectPanicClosed waits for s to close itself after a panic in one of its goroutines.
func expectPanicClosed(t *testing.T, s *Stream) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-s.Inbound():
			if !ok {
				pe, isPanic := core.AsPanic(s.Err())
				if !isPanic || pe.Component != core.ComponentRTP || len(pe.Stack) == 0 {
					t.Fatalf("Err = %v, want an rtp PanicError with a stack", s.Err())
				}
				// The stream is not left locked, and closing it again is harmless.
				_ = s.Stats()
				if err := s.Close(); err != nil {
					t.Fatalf("Close after the panic: %v", err)
				}
				return
			}
		case <-deadline:
			t.Fatal("stream not closed after the panic")
		}
	}
}

// A panic in any of a stream's goroutines (RTP reader, RTCP reader, pacer) closes that
// stream with a PanicError, and only that stream: the process survives and a second
// stream keeps running (readiness review S3).
func TestStreamPanicClosesOnlyThatStream(t *testing.T) {
	cases := []struct {
		name   string
		inject func(t *testing.T, s *Stream, clk *panicClock, peer *net.UDPConn)
	}{
		{"rtp_reader", func(t *testing.T, s *Stream, clk *panicClock, peer *net.UDPConn) {
			clk.armed.Store(true)
			if _, err := peer.WriteToUDPAddrPort(rawRTP(8, 1, 0, 7, make([]byte, 160)), s.LocalAddr()); err != nil {
				t.Fatal(err)
			}
		}},
		{"rtcp_reader", func(t *testing.T, s *Stream, clk *panicClock, peer *net.UDPConn) {
			clk.armed.Store(true)
			rtcpAddr := netip.AddrPortFrom(s.LocalAddr().Addr(), s.LocalAddr().Port()+1)
			if _, err := peer.WriteToUDPAddrPort([]byte{0x80, 201, 0, 1, 0, 0, 0, 7}, rtcpAddr); err != nil {
				t.Fatal(err)
			}
		}},
		{"pacer", func(t *testing.T, s *Stream, clk *panicClock, _ *net.UDPConn) {
			s.SetSource(panicSource{})
			clk.Advance(FrameDuration)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer := listenUDP(t)
			clk := &panicClock{fakeClock: newFakeClock()}
			s := newTestStream(t, Config{Clock: clk})
			s.SetRemote(Remote{Addr: addrOf(peer), PT: 8})
			s.Start()

			otherClk := newFakeClock()
			other := newTestStream(t, Config{Clock: otherClk})
			other.SetRemote(Remote{Addr: addrOf(peer), PT: 8})
			other.Start()

			tc.inject(t, s, clk, peer)
			expectPanicClosed(t, s)

			// The other stream still paces frames to its peer.
			other.Send(idFrame(1))
			otherClk.Advance(FrameDuration)
			if p := readPacket(t, peer); p.PayloadType != 8 {
				t.Fatalf("other stream sent %+v", p.Header)
			}
			if other.Err() != nil {
				t.Fatalf("other stream Err = %v", other.Err())
			}
		})
	}
}
