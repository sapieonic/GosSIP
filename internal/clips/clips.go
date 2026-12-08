// Package clips holds the operator-installed inbound fallback clips (DID fallback_clip_id).
//
// A clip is the file <dir>/<clip_id>.wav, where clip_id matches the DID schema
// (^[a-z0-9][a-z0-9_-]{0,63}$). It must be a mono 8000 Hz WAV, either G.711 A-law (format
// tag 6, 8 bits) or linear PCM (format tag 1, 16-bit little-endian, encoded to A-law at
// load), at most MaxDuration long. Load reads and checks every clip at start-up into
// memory as 20 ms A-law frames (the last frame padded with silence); a bad clip stops the
// start with an error naming the file. Other files in the directory are ignored.
package clips

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/rtp"
)

// MaxDuration is the longest clip accepted.
const MaxDuration = 60 * time.Second

// WAV format tags.
const (
	formatPCM  = 1
	formatALaw = 6
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Library is the set of loaded clips. It is immutable and safe for concurrent use; the
// zero value (and nil) has no clips.
type Library struct {
	clips map[string][]rtp.Frame
}

// Load reads every <id>.wav in dir. An empty dir gives an empty library (fallback clips
// disabled).
func Load(dir string) (*Library, error) {
	lib := &Library{clips: map[string][]rtp.Frame{}}
	if dir == "" {
		return lib, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("clips: %w", err)
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		id, ok := strings.CutSuffix(name, ".wav")
		if !ok || e.IsDir() || !idPattern.MatchString(id) {
			continue
		}
		frames, err := loadFile(filepath.Join(dir, name))
		if err != nil {
			errs = append(errs, fmt.Errorf("clips: %s: %w", name, err))
			continue
		}
		lib.clips[id] = frames
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return lib, nil
}

// ClipExists reports whether a clip with this id is loaded (dids.ClipChecker).
func (l *Library) ClipExists(id string) bool {
	if l == nil {
		return false
	}
	_, ok := l.clips[id]
	return ok
}

// Frames returns the clip's 20 ms A-law frames (shared; do not modify).
func (l *Library) Frames(id string) ([]rtp.Frame, bool) {
	if l == nil {
		return nil, false
	}
	f, ok := l.clips[id]
	return f, ok
}

// IDs lists the loaded clip ids, sorted.
func (l *Library) IDs() []string {
	if l == nil {
		return nil
	}
	out := make([]string, 0, len(l.clips))
	for id := range l.clips {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// maxFileSize bounds what is read: 60 s of 16-bit PCM plus generous headers.
const maxFileSize = int64(MaxDuration/time.Second)*rtp.SampleRate*2 + 64<<10

func loadFile(path string) ([]rtp.Frame, error) {
	f, err := os.Open(path) //nolint:gosec // G304: operator-configured clips directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxFileSize {
		return nil, fmt.Errorf("longer than %s", MaxDuration)
	}
	return Decode(raw)
}

// Decode parses a clip WAV and returns its A-law frames.
func Decode(raw []byte) ([]rtp.Frame, error) {
	if len(raw) < 12 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, errors.New("not a RIFF/WAVE file")
	}
	var (
		haveFmt          bool
		format, channels uint16
		rate             uint32
		bits             uint16
		data             []byte
		haveData         bool
	)
	for p := 12; p+8 <= len(raw); {
		id := string(raw[p : p+4])
		size := int(binary.LittleEndian.Uint32(raw[p+4 : p+8]))
		body := p + 8
		if size < 0 || body+size > len(raw) {
			if id == "data" { // tolerate a truncated or streaming-style data size
				size = len(raw) - body
			} else {
				return nil, fmt.Errorf("chunk %q overruns the file", id)
			}
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return nil, errors.New("short fmt chunk")
			}
			c := raw[body : body+size]
			format = binary.LittleEndian.Uint16(c[0:2])
			channels = binary.LittleEndian.Uint16(c[2:4])
			rate = binary.LittleEndian.Uint32(c[4:8])
			bits = binary.LittleEndian.Uint16(c[14:16])
			haveFmt = true
		case "data":
			data, haveData = raw[body:body+size], true
		}
		p = body + size + size%2
	}
	if !haveFmt || !haveData {
		return nil, errors.New("missing fmt or data chunk")
	}
	if channels != 1 || rate != rtp.SampleRate {
		return nil, fmt.Errorf("must be mono 8000 Hz (got %d channels, %d Hz)", channels, rate)
	}
	var alaw []byte
	switch {
	case format == formatALaw && bits == 8:
		alaw = data
	case format == formatPCM && bits == 16:
		alaw = make([]byte, len(data)/2)
		for i := range alaw {
			alaw[i] = rtp.EncodeALaw(int16(binary.LittleEndian.Uint16(data[2*i:])))
		}
	default:
		return nil, fmt.Errorf("must be A-law (format 6, 8 bits) or PCM (format 1, 16 bits); got format %d, %d bits", format, bits)
	}
	if len(alaw) == 0 {
		return nil, errors.New("no audio")
	}
	if time.Duration(len(alaw))*time.Second/rtp.SampleRate > MaxDuration {
		return nil, fmt.Errorf("longer than %s", MaxDuration)
	}
	frames := make([]rtp.Frame, (len(alaw)+rtp.FrameSamples-1)/rtp.FrameSamples)
	for i := range frames {
		frames[i].Silence()
		copy(frames[i][:], alaw[i*rtp.FrameSamples:])
	}
	return frames, nil
}

// Player plays frames once through the RTP stream's paced sender (rtp.FrameSource). Done
// is closed after the last frame was handed to the pacer.
type Player struct {
	mu     sync.Mutex
	frames []rtp.Frame
	next   int
	done   chan struct{}
	closed bool
}

// NewPlayer returns a player for frames.
func NewPlayer(frames []rtp.Frame) *Player {
	p := &Player{frames: frames, done: make(chan struct{})}
	if len(frames) == 0 {
		p.closed = true
		close(p.done)
	}
	return p
}

// NextFrame implements rtp.FrameSource.
func (p *Player) NextFrame() (rtp.Frame, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next >= len(p.frames) {
		return rtp.Frame{}, false
	}
	f := p.frames[p.next]
	p.next++
	if p.next == len(p.frames) && !p.closed {
		p.closed = true
		close(p.done)
	}
	return f, true
}

// Done is closed when every frame was played.
func (p *Player) Done() <-chan struct{} { return p.done }
