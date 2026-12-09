package ws

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestAliveOnFirstPong: the edge pings as soon as the socket opens, so a consumer that reads
// its socket proves it within a round trip, not after the 5 s ping interval.
func TestAliveOnFirstPong(t *testing.T) {
	cs := newConsumerServer(t)
	c, _ := cs.dial(testOptions()) // default 5 s ping interval
	select {
	case <-c.Alive():
	case <-time.After(2 * time.Second):
		t.Fatal("socket not alive although the consumer answers pings")
	}
}

// TestNotAliveWithoutPong: a consumer whose reader is stalled (no pong, no frame) never
// makes the socket alive; the socket fails on the ping timeout of the first ping.
func TestNotAliveWithoutPong(t *testing.T) {
	cs := newConsumerServer(t)
	cs.noPong = true
	opts := testOptions()
	opts.PingInterval = time.Hour // only the ping at open
	opts.PongTimeout = 100 * time.Millisecond
	c, _ := cs.dial(opts)
	waitDone(t, c)
	if isClosed(c.Alive()) {
		t.Fatal("alive without a pong or a frame")
	}
}

// TestAliveOnConsumerFrame: any frame from the consumer proves it reads the socket, even
// before a pong.
func TestAliveOnConsumerFrame(t *testing.T) {
	cs := newConsumerServer(t)
	cs.noPong = true
	opts := testOptions()
	opts.PingInterval = time.Hour
	opts.PongTimeout = time.Hour
	c, p := cs.dial(opts)
	if isClosed(c.Alive()) {
		t.Fatal("alive before anything was received")
	}
	if err := p.conn.Write(context.Background(), websocket.MessageText, []byte(`{"event":"clear"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Alive():
	case <-time.After(2 * time.Second):
		t.Fatal("socket not alive after a consumer frame")
	}
}
