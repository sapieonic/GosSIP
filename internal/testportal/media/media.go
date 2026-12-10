// Package media serves the edge's media WebSockets, runs the media modes, keeps the clip
// library and relays browser audio (docs/test-portal-design.md §4.7, §4.8). WP0 defines
// the seam and fakes; WP3 implements it, including the codec (codec.go, wav.go).
package media

import (
	"context"
	"errors"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Errors shared by implementations.
var (
	ErrUnknownCall = errors.New("media: no media session for this call")
	ErrUnknownClip = errors.New("media: unknown clip")
)

// FrameBytes is the size of one 20 ms A-law frame at 8 kHz.
const FrameBytes = 160

// PCMFrameBytes is the size of one 20 ms PCM16 LE frame at 8 kHz (browser protocol).
const PCMFrameBytes = 320

// Sessions owns the pending streams and one media session per call. Safe for concurrent
// use.
type Sessions interface {
	NewStream(mode model.MediaMode, clipID string) (streamURL, sid string)
	Serve(ctx context.Context, sid string, conn *websocket.Conn) // blocks until the socket ends
	SetMode(callID string, mode model.MediaMode, clipID string) error
	SendClear(callID string) error
	SendMark(callID string) (name string, err error)
	AttachBrowser(callID string, b BrowserPeer) (detach func(), err error)
	// Known reports whether sid is a pending or live stream id (the media upgrade is 404
	// otherwise).
	Known(sid string) bool
	// BrowserPCM sends one 320-byte PCM16 frame from the browser to the edge in browser
	// mode; false when it was dropped.
	BrowserPCM(callID string, pcm []byte) bool
}

// BrowserPeer is the tester's browser on GET /calls/{id}/audio.
type BrowserPeer interface {
	SendPCM(frame []byte) bool // 320 bytes PCM16 LE; false when dropped
	SendState(mode model.MediaMode, ws string)
	Close(code int, reason string)
}

// Clips is the library of uploaded clips (at most 10 × 60 s). Safe for concurrent use.
type Clips interface {
	Add(id string, wav []byte) (ClipInfo, error)
	Delete(id string)
	List() []ClipInfo
	Frames(id string) ([][FrameBytes]byte, bool)
}

// ClipInfo describes one clip in the library.
type ClipInfo struct {
	ID       string
	Frames   int           // 20 ms A-law frames
	Duration time.Duration // Frames × 20 ms
	Source   string        // how it was decoded, e.g. "pcm16 48000 Hz stereo, resampled"
	Bytes    int           // size of the uploaded file
	AddedAt  time.Time
}
