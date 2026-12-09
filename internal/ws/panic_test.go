package ws

import (
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/core"
)

// A panic in any of a socket's goroutines (reader, writer, pinger) fails that socket with
// a PanicError, closes it and leaves the process and every other socket running
// (readiness review S3).
func TestLoopPanicFailsOnlyThatSocket(t *testing.T) {
	cases := []struct {
		loop   string
		opts   func(o *Options)
		inject func(t *testing.T, c *Conn, p *peer)
	}{
		{"reader", func(o *Options) {
			o.Hooks.OnInvalid = func(InvalidReason) { panic("injected panic in the reader") }
		}, func(t *testing.T, c *Conn, p *peer) {
			if err := p.conn.Write(t.Context(), websocket.MessageText, []byte(`{"event":"nonsense"}`)); err != nil {
				t.Fatal(err)
			}
		}},
		{"writer", func(o *Options) {
			n := 0
			o.testHook = func(loop string) {
				if loop == "writer" {
					if n++; n == 2 {
						panic("injected panic in the writer")
					}
				}
			}
		}, func(t *testing.T, c *Conn, _ *peer) {
			if err := c.Send(&Media{Payload: silence(FrameBytes)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"pinger", func(o *Options) {
			o.PingInterval = 20 * time.Millisecond
			n := 0
			o.testHook = func(loop string) {
				// Not the first ping, which goes out as the socket opens (before
				// the test's first frame).
				if loop == "pinger" {
					if n++; n == 2 {
						panic("injected panic in the pinger")
					}
				}
			}
		}, func(*testing.T, *Conn, *peer) {}},
	}
	for _, tc := range cases {
		t.Run(tc.loop, func(t *testing.T) {
			cs := newConsumerServer(t)
			opts := testOptions()
			tc.opts(&opts)
			c, p := cs.dial(opts)
			other, op := newConsumerServer(t).dial(testOptions())
			for _, s := range []*Conn{c, other} {
				if err := s.Send(testStart()); err != nil {
					t.Fatal(err)
				}
			}
			readEdge(t, p)
			readEdge(t, op)

			tc.inject(t, c, p)
			waitDone(t, c)
			pe, ok := core.AsPanic(c.Err())
			if !ok || pe.Component != core.ComponentWS || len(pe.Stack) == 0 {
				t.Fatalf("Err = %v, want a ws PanicError", c.Err())
			}
			if _, open := <-c.Recv(); open {
				t.Fatal("Recv still open")
			}
			c.Stop(StopSystemShutdown) // returns at once, keeps the cause
			if _, ok := core.AsPanic(c.Err()); !ok {
				t.Fatalf("Err after Stop = %v", c.Err())
			}

			// The other socket still carries frames.
			if err := other.Send(&Media{Payload: silence(FrameBytes)}); err != nil {
				t.Fatal(err)
			}
			if f := readEdge(t, op); !isMedia(f.Frame) {
				t.Fatalf("other socket sent %+v", f.Frame)
			}
			if other.Err() != nil {
				t.Fatalf("other socket Err = %v", other.Err())
			}
		})
	}
}

func isMedia(f OutFrame) bool {
	_, ok := f.(*Media)
	return ok
}
