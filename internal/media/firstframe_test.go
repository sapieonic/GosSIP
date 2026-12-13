package media

import (
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/ws"
)

// TestBridgeFirstFrameOncePerDirection: OnFirstFrame reports the first trunk frame sent to
// the consumer and the first consumer audio frame, each exactly once however many follow
// (run with -race: the hook runs on the bridge goroutine while the test reads).
func TestBridgeFirstFrameOncePerDirection(t *testing.T) {
	var (
		mu    sync.Mutex
		calls = map[string]int{}
	)
	count := func(dir string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[dir]
	}
	h := startBridge(t, nil, BridgeConfig{OnFirstFrame: func(dir string) {
		mu.Lock()
		calls[dir]++
		mu.Unlock()
	}})
	if count(telemetry.DirectionToConsumer)+count(telemetry.DirectionToTrunk) != 0 {
		t.Fatal("hook called before any frame")
	}
	for i := range 20 {
		h.trunk.inbound <- filled(byte(i))
		if i%2 == 0 {
			h.recv(ws.InMedia{Payload: seqBytes(0, 160)})
		}
		_ = count(telemetry.DirectionToConsumer) // concurrent read
	}
	h.settle()
	eventually(t, "20 media frames", func() bool { return len(h.consumer.media()) >= 20 })
	if n := count(telemetry.DirectionToConsumer); n != 1 {
		t.Errorf("to_consumer calls %d, want 1", n)
	}
	if n := count(telemetry.DirectionToTrunk); n != 1 {
		t.Errorf("to_trunk calls %d, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Errorf("directions %v", calls)
	}
}

// TestBridgeNoFirstFrameWithoutAudio: a bridge that forwards nothing never calls the hook.
func TestBridgeNoFirstFrameWithoutAudio(t *testing.T) {
	called := make(chan string, 2)
	h := startBridge(t, nil, BridgeConfig{OnFirstFrame: func(dir string) { called <- dir }})
	h.recv(ws.InMark{Name: "m"})
	h.bridge.SetHold(true)
	h.settle() // held: not sent to the consumer
	select {
	case d := <-called:
		t.Fatalf("hook called for %s", d)
	default:
	}
}
