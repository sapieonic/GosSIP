package media

// Test doubles. This file is for tests only (this package's and other packages' handler
// tests); the portal binary never uses it: app.go wires the real implementations. It is
// not a _test.go file only so that tests in other packages can share it.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// FakeSessions is a Sessions for tests. It hands out stream URLs under Base, records mode
// changes, clears and marks per call, and closes any socket given to Serve at once.
// Calls are not checked: every call id is accepted.
type FakeSessions struct {
	Base string // e.g. "wss://portal.test/gossip/media/"; NewFakeSessions sets it

	mu       sync.Mutex
	n        int
	streams  map[string]model.MediaMode
	modes    map[string]model.MediaMode
	clears   map[string]int
	marks    map[string]int
	browsers map[string]BrowserPeer
	pcm      map[string]int
}

var _ Sessions = (*FakeSessions)(nil)

// NewFakeSessions returns a FakeSessions whose URLs start with base.
func NewFakeSessions(base string) *FakeSessions {
	return &FakeSessions{
		Base:     base,
		streams:  map[string]model.MediaMode{},
		modes:    map[string]model.MediaMode{},
		clears:   map[string]int{},
		marks:    map[string]int{},
		browsers: map[string]BrowserPeer{},
		pcm:      map[string]int{},
	}
}

// NewStream returns Base + "fake-<n>".
func (f *FakeSessions) NewStream(mode model.MediaMode, _ string) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	sid := fmt.Sprintf("fake-%d", f.n)
	f.streams[sid] = mode
	return f.Base + sid, sid
}

// Serve closes the socket with 1011 and returns.
func (f *FakeSessions) Serve(_ context.Context, _ string, conn *websocket.Conn) {
	_ = conn.Close(websocket.StatusInternalError, "fake media session")
}

// SetMode records the mode and counts a clear, as the real one sends clear first.
func (f *FakeSessions) SetMode(callID string, mode model.MediaMode, _ string) error {
	if !mode.Valid() {
		return fmt.Errorf("media: unknown mode %q", mode)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modes[callID] = mode
	f.clears[callID]++
	return nil
}

// SendClear counts a clear.
func (f *FakeSessions) SendClear(callID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears[callID]++
	return nil
}

// SendMark returns "tp-<n>" with a per-call counter from 1.
func (f *FakeSessions) SendMark(callID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marks[callID]++
	return fmt.Sprintf("tp-%d", f.marks[callID]), nil
}

// AttachBrowser keeps b as the call's browser, replacing (and closing with 4000) any
// earlier one.
func (f *FakeSessions) AttachBrowser(callID string, b BrowserPeer) (func(), error) {
	f.mu.Lock()
	old := f.browsers[callID]
	f.browsers[callID] = b
	f.mu.Unlock()
	if old != nil {
		old.Close(4000, "replaced")
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.browsers[callID] == b {
			delete(f.browsers, callID)
		}
	}, nil
}

// Mode returns the last mode set for callID.
func (f *FakeSessions) Mode(callID string) (model.MediaMode, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.modes[callID]
	return m, ok
}

// Clears returns how many clears were sent on callID (SendClear and SetMode).
func (f *FakeSessions) Clears(callID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clears[callID]
}

// Known is always false: the fake cannot serve a media socket, so every media upgrade is
// refused with 404 (failing closed).
func (f *FakeSessions) Known(string) bool { return false }

// BrowserPCM counts the frame and drops it (the fake has no edge to relay to).
func (f *FakeSessions) BrowserPCM(callID string, _ []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pcm[callID]++
	return false
}

// PCMFrames returns how many browser frames BrowserPCM was given for callID.
func (f *FakeSessions) PCMFrames(callID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pcm[callID]
}

// Browser returns the attached browser of callID, if any.
func (f *FakeSessions) Browser(callID string) (BrowserPeer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.browsers[callID]
	return b, ok
}

// FakeClips is a Clips for tests. It does not decode: the uploaded bytes are cut into
// 160-byte frames as they are (the last one padded with 0xD5, A-law silence).
type FakeClips struct {
	Clock func() time.Time // time.Now when nil

	mu    sync.Mutex
	clips map[string]fakeClip
}

type fakeClip struct {
	info   ClipInfo
	frames [][FrameBytes]byte
}

var _ Clips = (*FakeClips)(nil)

// Add stores the clip; it refuses an empty id or body.
func (f *FakeClips) Add(id string, wav []byte) (ClipInfo, error) {
	if id == "" || len(wav) == 0 {
		return ClipInfo{}, fmt.Errorf("media: empty clip id or file")
	}
	var frames [][FrameBytes]byte
	for b := wav; len(b) > 0; {
		var fr [FrameBytes]byte
		for i := range fr {
			fr[i] = 0xD5
		}
		n := copy(fr[:], b)
		b = b[n:]
		frames = append(frames, fr)
	}
	now := time.Now()
	if f.Clock != nil {
		now = f.Clock()
	}
	info := ClipInfo{ID: id, Frames: len(frames), Duration: time.Duration(len(frames)) * 20 * time.Millisecond,
		Source: "fake (not decoded)", Bytes: len(wav), AddedAt: now}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clips == nil {
		f.clips = map[string]fakeClip{}
	}
	f.clips[id] = fakeClip{info, frames}
	return info, nil
}

// Delete removes a clip.
func (f *FakeClips) Delete(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.clips, id)
}

// List returns the clips sorted by id.
func (f *FakeClips) List() []ClipInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ClipInfo, 0, len(f.clips))
	for _, c := range f.clips {
		out = append(out, c.info)
	}
	slices.SortFunc(out, func(a, b ClipInfo) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Frames returns a copy of the clip's frames.
func (f *FakeClips) Frames(id string) ([][FrameBytes]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.clips[id]
	if !ok {
		return nil, false
	}
	return slices.Clone(c.frames), true
}
