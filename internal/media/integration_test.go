package media

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/ws"
)

func newLoopbackStream(t *testing.T) *rtp.Stream {
	t.Helper()
	s, err := rtp.NewStream(rtp.Config{
		BindIP: netip.MustParseAddr("127.0.0.1"),
		// The default policy refuses loopback peers (SSRF guard).
		RemoteAllowed: func(a netip.Addr) bool { return a.IsLoopback() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestBridgeIntegration runs a real rtp.Stream pair over UDP loopback (ours and a simulated
// trunk) and a real ws.Conn against an httptest consumer, and checks that audio flows both
// ways and that a mark is echoed after its audio.
func TestBridgeIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Consumer side.
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{ws.Subprotocol}})
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- c
		<-ctx.Done()
	}))
	defer srv.Close()
	conn, err := ws.Dial(ctx, "ws://"+strings.TrimPrefix(srv.URL, "http://"), ws.Options{
		Consumer: "agency", Secrets: []core.Secret{"secret"}, AllowInsecureURLs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	peer := <-accepted
	defer func() { _ = peer.CloseNow() }()

	// Trunk side: ours and the simulated trunk, pointed at each other.
	ours, trunk := newLoopbackStream(t), newLoopbackStream(t)
	ours.SetRemote(rtp.Remote{Addr: trunk.LocalAddr(), PT: 8, Encoding: rtp.ALaw})
	trunk.SetRemote(rtp.Remote{Addr: ours.LocalAddr(), PT: 8, Encoding: rtp.ALaw})

	rec := &recTap{}
	b := NewBridge(ours, conn, rec, BridgeConfig{
		Start: &ws.Start{StreamID: "str_1", CallID: "call_1", Consumer: "agency",
			Direction: core.DirectionOutbound, Codec: ws.CodecPCMA},
	})
	bctx, bcancel := context.WithCancel(ctx)
	defer bcancel()
	runErr := make(chan error, 1)
	go func() { runErr <- b.Run(bctx) }()
	ours.Start()
	trunk.Start()

	// Trunk → consumer: the simulated trunk keeps sending a recognisable frame.
	trunkAudio := filled(0x55)
	go func() {
		tk := time.NewTicker(rtp.FrameDuration)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				trunk.Send(trunkAudio)
			}
		}
	}()

	// Consumer → trunk: 1 s of audio in an odd size, then a mark.
	consumerAudio := bytes.Repeat([]byte{0x2A}, 8000-7)
	for _, f := range []ws.InFrame{ws.InMedia{Payload: consumerAudio}, ws.InMark{Name: "end"}} {
		msg, err := ws.EncodeConsumerFrame(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatal(err)
		}
	}

	// The simulated trunk hears the consumer's audio.
	heard := make(chan struct{})
	go func() {
		defer close(heard)
		want := filled(0x2A)
		for f := range trunk.Inbound() {
			if f == want {
				return
			}
		}
	}()

	// The consumer gets start, the trunk's audio and the mark echo.
	var gotStart, gotAudio, gotMark bool
	for !gotStart || !gotAudio || !gotMark {
		_, data, err := peer.Read(ctx)
		if err != nil {
			t.Fatalf("consumer read: %v (start %v, audio %v, mark %v)", err, gotStart, gotAudio, gotMark)
		}
		ef, err := ws.DecodeEdgeFrame(data)
		if err != nil {
			t.Fatal(err)
		}
		switch f := ef.Frame.(type) {
		case *ws.Start:
			gotStart = true
		case *ws.Media:
			if !gotStart {
				t.Fatal("media before start")
			}
			if bytes.Equal(f.Payload, trunkAudio[:]) {
				gotAudio = true
			}
		case *ws.MarkEcho:
			if f.Name != "end" || f.Cleared {
				t.Fatalf("mark echo = %+v", f)
			}
			gotMark = true
		}
	}
	select {
	case <-heard:
	case <-ctx.Done():
		t.Fatal("the trunk never heard the consumer's audio")
	}
	if s := b.Stats(); s.FramesToTrunk != 50 || s.MarksPlayed != 1 { // 7993 bytes, padded before the mark
		t.Fatalf("stats = %+v", s)
	}
	if tr, co := rec.counts(); tr == 0 || co == 0 {
		t.Fatalf("recorder saw %d/%d frames", tr, co)
	}

	bcancel()
	if err := <-runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	go func() {
		for {
			if _, _, err := peer.Read(ctx); err != nil {
				return
			}
		}
	}()
	conn.Stop(ws.StopRemoteHangup)
	if !errors.Is(conn.Err(), ws.ErrStopped) {
		t.Fatalf("socket ended with %v", conn.Err())
	}
}
