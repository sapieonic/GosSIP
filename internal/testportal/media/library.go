package media

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Clip library limits (§4.7, §4.10).
const (
	MaxClips       = 10
	MaxUploadBytes = 8 << 20
)

// ClipIDPattern is what a clip id must match.
var ClipIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Errors of the clip library.
var (
	ErrBadClipID    = errors.New("media: a clip id is 1 to 64 characters: lower-case letters, digits, '-' and '_', starting with a letter or digit")
	ErrTooManyClips = fmt.Errorf("media: the library holds at most %d clips; delete one first", MaxClips)
	ErrClipTooLarge = fmt.Errorf("media: the file is larger than %d MiB", MaxUploadBytes>>20)
	// ErrDecodeBusy: another upload is being decoded (one at a time, so uploads cannot
	// tie up every CPU).
	ErrDecodeBusy = errors.New("media: another clip is being decoded; try again in a few seconds")
)

// Library is the in-memory clip library (the real Clips). Safe for concurrent use.
type Library struct {
	clock  func() time.Time
	decode chan struct{} // one decode at a time; a second upload meanwhile gets ErrDecodeBusy
	onDec  func()        // tests: called while the decode slot is held

	mu    sync.Mutex
	clips map[string]libClip
}

type libClip struct {
	info   ClipInfo
	frames [][FrameBytes]byte
}

var _ Clips = (*Library)(nil)

// NewClips returns an empty library; clock stamps AddedAt (time.Now when nil).
func NewClips(clock func() time.Time) *Library {
	if clock == nil {
		clock = time.Now
	}
	return &Library{clock: clock, clips: map[string]libClip{}, decode: make(chan struct{}, 1)}
}

// ClipIDFromName derives a clip id from an uploaded file name: the base name without its
// extension, lower-cased, other characters replaced by '-', cut to 64 characters. It
// returns "" when nothing usable is left.
func ClipIDFromName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	id := strings.TrimLeft(b.String(), "-_")
	if len(id) > 64 {
		id = id[:64]
	}
	if !ClipIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// Add decodes wav (DecodeWAV) and stores it under id, replacing a clip with the same id. Only
// one decode runs at a time: while one runs, Add returns ErrDecodeBusy at once.
func (l *Library) Add(id string, wav []byte) (ClipInfo, error) {
	if !ClipIDPattern.MatchString(id) {
		return ClipInfo{}, ErrBadClipID
	}
	if len(wav) > MaxUploadBytes {
		return ClipInfo{}, ErrClipTooLarge
	}
	l.mu.Lock()
	_, exists := l.clips[id]
	full := len(l.clips) >= MaxClips
	l.mu.Unlock()
	if full && !exists {
		return ClipInfo{}, ErrTooManyClips
	}
	select {
	case l.decode <- struct{}{}:
	default:
		return ClipInfo{}, ErrDecodeBusy
	}
	if l.onDec != nil {
		l.onDec()
	}
	frames, source, err := decodeWAV(wav)
	<-l.decode
	if err != nil {
		return ClipInfo{}, fmt.Errorf("media: clip refused: %w", err)
	}
	info := ClipInfo{
		ID: id, Frames: len(frames), Duration: time.Duration(len(frames)) * 20 * time.Millisecond,
		Source: source, Bytes: len(wav), AddedAt: l.clock(),
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.clips[id]; !exists && len(l.clips) >= MaxClips {
		return ClipInfo{}, ErrTooManyClips
	}
	l.clips[id] = libClip{info: info, frames: frames}
	return info, nil
}

// Delete removes a clip (a call playing it keeps its own copy).
func (l *Library) Delete(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clips, id)
}

// List returns the clips sorted by id.
func (l *Library) List() []ClipInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ClipInfo, 0, len(l.clips))
	for _, c := range l.clips {
		out = append(out, c.info)
	}
	slices.SortFunc(out, func(a, b ClipInfo) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Frames returns a copy of the clip's frames.
func (l *Library) Frames(id string) ([][FrameBytes]byte, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.clips[id]
	if !ok {
		return nil, false
	}
	return slices.Clone(c.frames), true
}
