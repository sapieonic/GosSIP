package recording

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/rtp"
)

// Alignment tolerances, in 20 ms slots (see the package documentation).
const (
	// AlignSlack is how far a side may lag the media clock before silence is inserted
	// (100 ms). It absorbs scheduling jitter between the two taps.
	AlignSlack = 5
	// MaxAhead is how far a side may run ahead of the media clock before its frames are
	// dropped (500 ms).
	MaxAhead = 25
)

// Sides of a recording.
const (
	sideTrunk    = 0
	sideConsumer = 1
)

// writeBufferSize is about one second of stereo audio.
const writeBufferSize = 32 << 10

type pcmFrame [rtp.FrameSamples]int16

// RecorderStats count what a Recorder did, for logs and tests.
type RecorderStats struct {
	// Frames is the number of frames received per side (trunk, consumer).
	Frames [2]int64
	// Padded is the number of silence frames inserted per side.
	Padded [2]int64
	// Dropped is the number of frames dropped per side for running too far ahead.
	Dropped [2]int64
}

// Recorder writes one call's stereo recording. It implements the media bridge's
// recorder tap (Trunk, Consumer); both may be called from different goroutines. Write
// errors stop the recording; Close reports them and still completes what was written.
type Recorder struct {
	spool *Spool

	mu      sync.Mutex
	item    SpoolItem
	f       *os.File
	bw      *bufio.Writer
	pending [2][]pcmFrame // decoded frames not yet interleaved
	slots   [2]int64      // slots filled per side, written or pending
	flushed int64         // stereo slots written
	err     error         // first write error
	closed  bool
	stats   RecorderStats
	block   [slotBytes]byte
}

// Start begins recording a call now: it writes the metadata, then creates
// <call_id>.wav.tmp with a placeholder header. Slot 0 of the media clock is this moment,
// so a recording started mid-call covers the rest of the call.
func (s *Spool) Start(m Meta) (*Recorder, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	if !s.activate(m.CallID) {
		return nil, ErrAlreadyStarted
	}
	r, err := s.start(m)
	if err != nil {
		s.deactivate(m.CallID)
		return nil, err
	}
	return r, nil
}

func (s *Spool) start(m Meta) (*Recorder, error) {
	if _, err := os.Stat(s.metaPath(m.CallID)); err == nil {
		return nil, ErrAlreadyStarted
	}
	now := s.clock.Now()
	it := SpoolItem{
		Version: itemVersion, State: StateRecording,
		CallID: m.CallID, Consumer: m.Consumer, Direction: m.Direction, ClientRef: m.ClientRef,
		CallbackURLs: m.CallbackURLs, Bucket: m.Bucket, Region: m.Region, Prefix: m.Prefix,
		Key:          ObjectKey(m.Prefix, m.CallID, now),
		EventID:      callbacks.NewEventID(),
		NextSequence: max(m.NextSequence, 1),
		StartedAt:    now, CreatedAt: now,
	}
	if err := s.save(it); err != nil {
		return nil, fmt.Errorf("recording: writing metadata: %w", err)
	}
	f, err := os.OpenFile(s.tmpWavPath(m.CallID), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		_ = removeIfExists(s.metaPath(m.CallID))
		return nil, fmt.Errorf("recording: creating audio file: %w", err)
	}
	h := wavHeader(0)
	if _, err := f.Write(h[:]); err != nil {
		_ = f.Close()
		_ = removeIfExists(s.tmpWavPath(m.CallID))
		_ = removeIfExists(s.metaPath(m.CallID))
		return nil, fmt.Errorf("recording: writing header: %w", err)
	}
	return &Recorder{spool: s, item: it, f: f, bw: bufio.NewWriterSize(f, writeBufferSize)}, nil
}

// Item returns the recording's metadata as it stands.
func (r *Recorder) Item() SpoolItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.item
}

// Stats returns the recorder's counters.
func (r *Recorder) Stats() RecorderStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// Trunk records a frame received from the trunk (channel 0).
func (r *Recorder) Trunk(f rtp.Frame) { r.add(sideTrunk, &f) }

// Consumer records a frame the consumer sent, as played to the trunk (channel 1).
func (r *Recorder) Consumer(f rtp.Frame) { r.add(sideConsumer, &f) }

// slotAt returns the media-clock slot of t.
func (r *Recorder) slotAt(t time.Time) int64 {
	d := t.Sub(r.item.StartedAt)
	if d < 0 {
		return 0
	}
	return int64(d / rtp.FrameDuration)
}

func (r *Recorder) add(side int, f *rtp.Frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.err != nil {
		return
	}
	r.stats.Frames[side]++
	e := r.slotAt(r.spool.clock.Now())
	if r.slots[side] > e+MaxAhead {
		r.stats.Dropped[side]++
		return
	}
	if r.slots[side] < e-AlignSlack {
		r.padTo(side, e)
	}
	if other := 1 - side; r.slots[other] < e-AlignSlack {
		r.padTo(other, e-AlignSlack)
	}
	var p pcmFrame
	rtp.ALawToPCM(p[:], f[:])
	r.pending[side] = append(r.pending[side], p)
	r.slots[side]++
	r.flush()
}

// padTo fills a side with silence up to slot n.
func (r *Recorder) padTo(side int, n int64) {
	for r.slots[side] < n {
		r.pending[side] = append(r.pending[side], pcmFrame{})
		r.slots[side]++
		r.stats.Padded[side]++
	}
}

// flush interleaves every slot both sides have and writes it.
func (r *Recorder) flush() {
	n := min(r.slots[0], r.slots[1]) - r.flushed
	le := binary.LittleEndian
	for range n {
		if r.err != nil {
			return
		}
		if (r.flushed+1)*slotBytes > maxDataSize {
			r.err = errors.New("recording: maximum WAV size reached")
			return
		}
		t, c := &r.pending[0][0], &r.pending[1][0]
		for i := range rtp.FrameSamples {
			le.PutUint16(r.block[i*BlockAlign:], uint16(t[i]))
			le.PutUint16(r.block[i*BlockAlign+2:], uint16(c[i]))
		}
		r.pending[0], r.pending[1] = r.pending[0][1:], r.pending[1][1:]
		if _, err := r.bw.Write(r.block[:]); err != nil {
			r.err = err
			return
		}
		r.flushed++
	}
	for side := range r.pending {
		if len(r.pending[side]) == 0 {
			r.pending[side] = r.pending[side][:0:0] // release the consumed backing array
		}
	}
}

// Close stops recording: both sides are padded with silence to the elapsed time, the
// header is fixed, the file is fsynced and renamed to <call_id>.wav and the metadata is
// updated. The returned item is ready for Uploader.Enqueue (set NextSequence first if
// the callback sequence moved on). After a write error Close still completes the file
// with the audio that reached the disk and returns the item together with the error.
// Calling Close again returns ErrRecorderClosed.
func (r *Recorder) Close() (SpoolItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return r.item, ErrRecorderClosed
	}
	r.closed = true
	defer r.spool.deactivate(r.item.CallID)
	s := r.spool
	now := s.clock.Now()
	if r.err == nil {
		end := max(r.slots[0], r.slots[1], r.slotAt(now))
		r.padTo(sideTrunk, end)
		r.padTo(sideConsumer, end)
		r.flush()
	}
	writeErr := r.err
	if writeErr == nil {
		writeErr = r.bw.Flush()
	}
	dataLen := r.flushed * slotBytes
	if writeErr != nil {
		dataLen = -1 // keep whatever reached the disk
	}
	r.pending = [2][]pcmFrame{}
	_, err := finalizeOpen(r.f, dataLen)
	if cerr := r.f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// The item stays as recording on disk; the start-up scan repairs it.
		return r.item, errors.Join(writeErr, fmt.Errorf("recording: completing file: %w", err))
	}
	it := r.item
	it.EndedAt = now
	it.ClosedAt = now
	if err := s.completeFromFile(&it, s.tmpWavPath(it.CallID)); err != nil {
		return r.item, errors.Join(writeErr, err)
	}
	if err := os.Rename(s.tmpWavPath(it.CallID), s.wavPath(it.CallID)); err != nil {
		return r.item, errors.Join(writeErr, err)
	}
	if err := syncDir(s.dir); err != nil {
		return r.item, errors.Join(writeErr, err)
	}
	if err := s.save(it); err != nil {
		return r.item, errors.Join(writeErr, err)
	}
	r.item = it
	if writeErr != nil {
		writeErr = fmt.Errorf("recording: audio truncated after a write error: %w", writeErr)
	}
	return it, writeErr
}
