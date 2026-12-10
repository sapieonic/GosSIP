package media

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Browser audio socket protocol (§4.8).
const (
	BrowserQueueFrames = 50              // writer queue per browser socket (1 s of audio)
	BrowserReadLimit   = 4 << 10         // largest browser message accepted
	HelloTimeout       = 5 * time.Second // the hello message must arrive within this
)

// Hello is the browser's first message: {"type":"hello","csrf":"…","talk":true|false}.
type Hello struct {
	Type string `json:"type"`
	CSRF string `json:"csrf"`
	Talk bool   `json:"talk"`
}

// ErrBadHello is returned by ReadHello for anything but a hello text message.
var ErrBadHello = errors.New("media: the first browser message must be a hello")

// ReadHello reads the browser's first message within HelloTimeout. The caller checks the
// CSRF token and closes the socket with 1008 when it is wrong.
func ReadHello(ctx context.Context, conn *websocket.Conn) (Hello, error) {
	ctx, cancel := context.WithTimeout(ctx, HelloTimeout)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return Hello{}, err
	}
	var h Hello
	if typ != websocket.MessageText || json.Unmarshal(data, &h) != nil || h.Type != "hello" {
		return Hello{}, ErrBadHello
	}
	return h, nil
}

// BrowserConn is a BrowserPeer over a browser WebSocket: PCM frames are sent as binary
// messages, state as text JSON, through a queue of 50 frames that drops the oldest.
type BrowserConn struct {
	conn    *websocket.Conn
	q       *outQueue
	dropped atomic.Int64
}

var _ BrowserPeer = (*BrowserConn)(nil)

// SendPCM queues one PCM16 frame; it reports false when an older frame had to be dropped.
func (b *BrowserConn) SendPCM(frame []byte) bool {
	f := make([]byte, len(frame))
	copy(f, frame)
	if b.q.push(outFrame{b: f, media: true, typ: websocket.MessageBinary}) {
		b.dropped.Add(1)
		return false
	}
	return true
}

type browserState struct {
	Type string          `json:"type"`
	Mode model.MediaMode `json:"mode"`
	WS   string          `json:"ws"`
}

// SendState queues {"type":"state","mode":…,"ws":…}; for "closed" also {"type":"bye"}.
func (b *BrowserConn) SendState(mode model.MediaMode, ws string) {
	msg, _ := json.Marshal(browserState{Type: "state", Mode: mode, WS: ws})
	b.q.push(outFrame{b: msg, typ: websocket.MessageText})
	if ws == "closed" {
		b.q.push(outFrame{b: []byte(`{"type":"bye"}`), typ: websocket.MessageText})
	}
}

// Close closes the socket without waiting for the browser.
func (b *BrowserConn) Close(code int, reason string) {
	go func() { _ = b.conn.Close(websocket.StatusCode(code), reason) }() //nolint:gosec // G115: close codes are small
}

// BrowserStats counts what ServeBrowser dropped.
type BrowserStats struct {
	ToBrowserDropped int64 // edge audio dropped because the browser was slow
	BadFrames        int   // browser messages that were not 320-byte binary frames
	TalkDropped      int   // browser audio not relayed (talk off, wrong mode, queue full)
}

// pcmRelay is implemented by Manager; the fake Sessions does not relay browser audio.
type pcmRelay interface {
	BrowserPCM(callID string, pcm []byte) bool
}

// ServeBrowser attaches conn as the browser of callID and relays until the socket ends.
// With talk, 320-byte PCM16 frames from the browser go to the edge in browser mode.
func ServeBrowser(ctx context.Context, conn *websocket.Conn, s Sessions, callID string, talk bool) BrowserStats {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn.SetReadLimit(BrowserReadLimit)
	b := &BrowserConn{conn: conn, q: newOutQueue(BrowserQueueFrames)}
	go b.q.writeLoop(ctx, conn, cancel)
	var st BrowserStats
	detach, err := s.AttachBrowser(callID, b)
	if err != nil {
		_ = conn.Close(websocket.StatusTryAgainLater, "no browser audio now")
		return st
	}
	defer detach()
	relay, _ := s.(pcmRelay)
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		switch {
		case typ != websocket.MessageBinary:
			// Text from the browser after hello carries nothing; ignore it.
		case len(data) != PCMFrameBytes:
			st.BadFrames++
		case !talk || relay == nil || !relay.BrowserPCM(callID, data):
			st.TalkDropped++
		}
	}
	st.ToBrowserDropped = b.dropped.Load()
	return st
}
