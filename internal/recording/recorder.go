package recording

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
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

// DefaultTapQueue is the default capacity of the queue between a Recorder's taps and its
// writer goroutine: about 2.5 s of both sides. A full queue (the disk stalls) drops
// frames, counted in RecorderStats.Overflow, rather than blocking the media path.
const DefaultTapQueue = 256

// RecorderStats count what a Recorder did, for logs and tests.
type RecorderStats struct {
	// Frames is the number of frames received per side (trunk, consumer).
	Frames [2]int64
	// Padded is the number of silence frames inserted per side.
	Padded [2]int64
	// Dropped is the number of frames dropped per side for running too far ahead.
	Dropped [2]int64
	// Overflow is the number of frames dropped per side because the writer fell behind
	// and the tap queue was full.
	Overflow [2]int64
}

// tapFrame is one frame handed from a tap to the writer, stamped with the media-clock
// time at which it was tapped so its slot does not depend on when it is written.
type tapFrame struct {
	at   time.Time
	side int
	f    rtp.Frame
}

// Recorder writes one call's stereo recording. It implements the media bridge's
// recorder tap (Trunk, Consumer); both may be called from different goroutines and
// never block or touch the disk: they stamp the frame with the current time and hand it
// to the recorder's writer goroutine through a bounded queue, dropping it (counted) when
// the queue is full. The writer places frames on the media clock, writes the file and,
// after Close, finalises it. Write errors stop the recording; the finalised result
// reports them and still completes what was written.
type Recorder struct {
	spool *Spool
	meta  SpoolItem // as started; never changes

	ch       chan tapFrame
	stop     chan struct{} // closed by Close
	done     chan struct{} // closed by the writer once the file is finalised
	closing  atomic.Bool
	closeAt  time.Time // written by Close before stop is closed
	overflow [2]atomic.Int64

	// Writer state. The writer goroutine is the only one that changes it; mu lets Stats
	// read it.
	mu      sync.Mutex
	f       *os.File
	bw      *bufio.Writer
	pending [2][]pcmFrame // decoded frames not yet interleaved
	slots   [2]int64      // slots filled per side, written or pending
	flushed int64         // stereo slots written
	err     error         // first write error
	stats   RecorderStats
	block   [slotBytes]byte

	// The finalised item and error; valid once done is closed.
	final    SpoolItem
	finalErr error

	// Writer goroutine only: finalising has begun; done has been closed.
	finishing, finished bool
}

// Start begins recording a call now: it writes the metadata, then creates
// <call_id>.wav.tmp with a placeholder header and starts the recorder's writer. Slot 0
// of the media clock is this moment, so a recording started mid-call covers the rest of
// the call.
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
	s.setRecorder(m.CallID, r)
	go r.write()
	return r, nil
}

func (s *Spool) start(m Meta) (*Recorder, error) {
	if _, err := os.Stat(s.metaPath(m.CallID)); err == nil {
		return nil, ErrAlreadyStarted
	}
	now := s.clock.Now()
	owner := m.BucketOwner
	it := SpoolItem{
		Version: itemVersion, State: StateRecording,
		CallID: m.CallID, Consumer: m.Consumer, Direction: m.Direction, ClientRef: m.ClientRef,
		CallbackURLs: m.CallbackURLs, Bucket: m.Bucket, Region: m.Region, Prefix: m.Prefix,
		BucketOwner:  &owner, // guard:M58
		Key:          ObjectKey(m.Prefix, m.CallID, now),
		EventID:      callbacks.NewEventID(),
		NextSequence: max(m.NextSequence, 1),
		StartedAt:    now, CreatedAt: now,
		TraceParent: m.TraceParent,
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
	return &Recorder{
		spool: s, meta: it, f: f, bw: bufio.NewWriterSize(f, writeBufferSize),
		ch: make(chan tapFrame, s.tapQueue), stop: make(chan struct{}), done: make(chan struct{}),
	}, nil
}

// Item returns the recording's metadata: as started until the recording is finalised,
// then the finalised item.
func (r *Recorder) Item() SpoolItem {
	select {
	case <-r.done:
		return r.final
	default:
		return r.meta
	}
}

// Stats returns the recorder's counters. Frames still queued for the writer are not
// counted yet; after Wait the counters are final.
func (r *Recorder) Stats() RecorderStats {
	r.mu.Lock()
	st := r.stats
	r.mu.Unlock()
	for side := range st.Overflow {
		st.Overflow[side] = r.overflow[side].Load()
	}
	return st
}

// Trunk records a frame received from the trunk (channel 0). It never blocks.
func (r *Recorder) Trunk(f rtp.Frame) { r.tap(sideTrunk, &f) }

// Consumer records a frame the consumer sent, as played to the trunk (channel 1). It
// never blocks.
func (r *Recorder) Consumer(f rtp.Frame) { r.tap(sideConsumer, &f) }

func (r *Recorder) tap(side int, f *rtp.Frame) {
	if r.closing.Load() {
		return
	}
	select {
	case r.ch <- tapFrame{at: r.spool.clock.Now(), side: side, f: *f}:
	default:
		r.overflow[side].Add(1)
	}
}

// slotAt returns the media-clock slot of t.
func (r *Recorder) slotAt(t time.Time) int64 {
	d := t.Sub(r.meta.StartedAt)
	if d < 0 {
		return 0
	}
	return int64(d / rtp.FrameDuration)
}

// write is the writer goroutine: it places tapped frames until Close, then writes what
// is still queued and finalises the file. A panic there (a bug, on one call's recording)
// is contained like a write error: the recording stops taking audio, is completed with
// what reached the disk when the call ends and reported as failed or truncated, the
// call itself carries on, and the process and every other recording are untouched.
func (r *Recorder) write() {
	for !r.writeContained() {
	}
}

// writeContained runs the writer loop until the file is finalised (true) or a panic is
// recovered (false: the loop is entered again, the recording now in error).
func (r *Recorder) writeContained() (finished bool) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		pe := core.NewPanicError(core.ComponentRecorder, v)
		pe.Log(r.spool.log, "panic in recording writer; stopping the recording", "call_id", r.meta.CallID,
			"consumer", string(r.meta.Consumer))
		if r.spool.onPanic != nil {
			r.spool.onPanic(r.meta.Consumer)
		}
		r.mu.Lock()
		r.fail(pe)
		r.mu.Unlock()
		if r.finishing && !r.finished {
			// Finalising itself panicked: publish what we have so Wait and the uploader
			// do not wait forever; the start-up scan repairs the file.
			r.final, r.finalErr = r.meta, pe
			r.spool.deactivate(r.meta.CallID)
			r.finished = true
			close(r.done)
		}
		finished = r.finished
	}()
	r.writeLoop()
	return true
}

func (r *Recorder) writeLoop() {
	for {
		select {
		case tf := <-r.ch:
			r.place(&tf)
		case <-r.stop:
			for {
				select {
				case tf := <-r.ch:
					r.place(&tf)
				default:
					r.finishing = true
					r.finish()
					return
				}
			}
		}
	}
}

// place puts one frame on the media clock at the slot of its tap time.
func (r *Recorder) place(tf *tapFrame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	side := tf.side
	r.stats.Frames[side]++
	e := r.slotAt(tf.at)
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
	rtp.ALawToPCM(p[:], tf.f[:])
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
			r.fail(errors.New("recording: maximum WAV size reached"))
			return
		}
		t, c := &r.pending[0][0], &r.pending[1][0]
		for i := range rtp.FrameSamples {
			le.PutUint16(r.block[i*BlockAlign:], uint16(t[i]))
			le.PutUint16(r.block[i*BlockAlign+2:], uint16(c[i]))
		}
		r.pending[0], r.pending[1] = r.pending[0][1:], r.pending[1][1:]
		if _, err := r.bw.Write(r.block[:]); err != nil {
			r.fail(err)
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

// fail records the first write error (r.mu held) and persists Truncated in the metadata
// at once: the process is most likely to die right after a write error (disk full), and
// the start-up scan must not upload the partial file as complete. If the save fails too
// the scan still treats a file it repairs as truncated.
func (r *Recorder) fail(err error) {
	if r.err != nil {
		return
	}
	r.err = err
	it := r.meta
	it.Truncated = true
	if serr := r.spool.save(it); serr != nil {
		r.spool.log.Warn("recording: could not persist the truncated flag", "call_id", it.CallID, "error", serr)
	}
}

// Close stops recording and returns at once, without touching the disk: it is called on
// the call actor. The returned item is in state closing, with EndedAt and an estimated
// DurationMS (the elapsed media-clock slots); it can be handed to Uploader.Enqueue (set
// NextSequence first if the callback sequence moved on), which waits for the
// finalisation before uploading. Frames tapped after Close are ignored.
//
// The writer goroutine then finalises the file: both sides are padded with silence to
// the elapsed time, the buffer is flushed, the header fixed, the file fsynced and
// renamed to <call_id>.wav, the SHA-256 computed and the metadata updated to closed.
// Wait returns that result. Crash safety is unchanged: until the metadata says closed,
// the start-up scan repairs the file.
//
// Calling Close again returns ErrRecorderClosed.
func (r *Recorder) Close() (SpoolItem, error) {
	if !r.closing.CompareAndSwap(false, true) {
		return r.Item(), ErrRecorderClosed
	}
	now := r.spool.clock.Now()
	r.closeAt = now
	close(r.stop)
	it := r.meta
	it.State = StateClosing
	it.EndedAt = now
	it.DurationMS = (time.Duration(r.slotAt(now)) * rtp.FrameDuration).Milliseconds()
	return it, nil
}

// Done returns a channel that is closed once the recording is finalised after Close.
func (r *Recorder) Done() <-chan struct{} { return r.done }

// Wait blocks until the recording is finalised after Close and returns the closed item,
// ready for upload. After a write error the file is still completed with the audio that
// reached the disk and the item is returned together with the error. If the file could
// not be completed the item stays in state recording (the start-up scan repairs it) and
// the error says why. Wait must only be called after Close.
func (r *Recorder) Wait() (SpoolItem, error) {
	<-r.done
	return r.final, r.finalErr
}

// finish finalises the file on the writer goroutine, then publishes the result.
func (r *Recorder) finish() {
	it, err := r.finalise()
	r.final, r.finalErr = it, err
	r.spool.deactivate(r.meta.CallID)
	r.finished = true
	close(r.done)
}

func (r *Recorder) finalise() (SpoolItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.spool
	now := r.closeAt
	if r.err == nil {
		end := max(r.slots[0], r.slots[1], r.slotAt(now))
		r.padTo(sideTrunk, end)
		r.padTo(sideConsumer, end)
		r.flush()
	}
	if r.err == nil {
		if err := r.bw.Flush(); err != nil {
			r.fail(err)
		}
	}
	writeErr := r.err
	dataLen := r.flushed * slotBytes
	// base is returned when the file cannot be completed; the uploader repairs it from
	// disk and keeps its Truncated flag.
	base := r.meta
	if writeErr != nil {
		dataLen = -1 // keep whatever reached the disk
		base.Truncated = true
	}
	r.pending = [2][]pcmFrame{}
	_, err := finalizeOpen(r.f, dataLen)
	if cerr := r.f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// The item stays as recording on disk; the start-up scan repairs it.
		return base, errors.Join(writeErr, fmt.Errorf("recording: completing file: %w", err))
	}
	it := base
	it.EndedAt = now
	it.ClosedAt = now
	if err := s.completeFromFile(&it, s.tmpWavPath(it.CallID)); err != nil {
		return base, errors.Join(writeErr, err)
	}
	if err := os.Rename(s.tmpWavPath(it.CallID), s.wavPath(it.CallID)); err != nil {
		return base, errors.Join(writeErr, err)
	}
	if err := syncDir(s.dir); err != nil {
		return base, errors.Join(writeErr, err)
	}
	if err := s.save(it); err != nil {
		return base, errors.Join(writeErr, err)
	}
	if writeErr != nil {
		writeErr = fmt.Errorf("recording: audio truncated after a write error: %w", writeErr)
	}
	return it, writeErr
}
