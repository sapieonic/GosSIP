package recording

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
)

// Spool file name suffixes.
const (
	wavSuffix  = ".wav"
	metaSuffix = ".json"
	tmpSuffix  = ".tmp"
	// FailedDir is the spool subdirectory that receives items the uploader gave up on.
	FailedDir = "failed"
)

// SpoolOptions configure a Spool. Dir is required.
type SpoolOptions struct {
	// Dir is the spool directory; it is created if missing.
	Dir string
	// TapQueue is the number of frames each Recorder buffers between the media taps and
	// its writer goroutine (default 256, about 2.5 s of both sides); beyond it frames are
	// dropped and counted rather than blocking the media path.
	TapQueue int
	Clock    Clock
	Logger   *slog.Logger
	// OnPanic is told about a panic recovered in a recorder's writer
	// (sip_panics_total{component="recorder"}). Optional.
	OnPanic func(consumer core.ConsumerID)
}

// Spool is the local directory where recordings are written and wait for upload. It is
// safe for concurrent use.
type Spool struct {
	dir      string
	tapQueue int
	clock    Clock
	log      *slog.Logger
	onPanic  func(core.ConsumerID)

	mu     sync.Mutex
	active map[string]*Recorder // call ids with a Recorder in this process, until it is finalised
}

// NewSpool opens (creating if needed) the spool directory.
func NewSpool(o SpoolOptions) (*Spool, error) {
	if o.Dir == "" {
		return nil, errors.New("recording: SpoolOptions.Dir is required")
	}
	if err := os.MkdirAll(filepath.Join(o.Dir, FailedDir), 0o750); err != nil {
		return nil, fmt.Errorf("recording: creating spool: %w", err)
	}
	s := &Spool{dir: o.Dir, tapQueue: o.TapQueue, clock: o.Clock, log: o.Logger, onPanic: o.OnPanic, active: map[string]*Recorder{}}
	if s.clock == nil {
		s.clock = realClock{}
	}
	if s.tapQueue <= 0 {
		s.tapQueue = DefaultTapQueue
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

// Dir returns the spool directory.
func (s *Spool) Dir() string { return s.dir }

func (s *Spool) metaPath(callID string) string { return filepath.Join(s.dir, callID+metaSuffix) }
func (s *Spool) wavPath(callID string) string  { return filepath.Join(s.dir, callID+wavSuffix) }
func (s *Spool) tmpWavPath(callID string) string {
	return filepath.Join(s.dir, callID+wavSuffix+tmpSuffix)
}

// save writes an item's metadata atomically.
func (s *Spool) save(it SpoolItem) error {
	b, err := json.MarshalIndent(it, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.metaPath(it.CallID), b)
}

func (s *Spool) load(callID string) (SpoolItem, error) {
	b, err := os.ReadFile(s.metaPath(callID))
	if err != nil {
		return SpoolItem{}, err
	}
	var it SpoolItem
	if err := json.Unmarshal(b, &it); err != nil {
		return SpoolItem{}, fmt.Errorf("%w: %w", errInvalidMetadata, err)
	}
	if err := it.validate(); err != nil {
		return SpoolItem{}, err
	}
	if it.CallID != callID {
		return SpoolItem{}, fmt.Errorf("%w: call_id %q in %s", errInvalidMetadata, it.CallID, callID+metaSuffix)
	}
	return it, nil
}

// RaiseNextSequence makes the recording callback of callID's spool item carry at least
// seq, saving the metadata atomically when it changes. The crash-recovery journal (ADR
// 0030) calls it at start-up, before the Uploader's scan, after it has queued the
// call's final hangup or inbound-status: the recording callback must come after it. ok is
// false when the spool holds no item for callID that will produce a recording callback
// (no metadata, unreadable metadata, or a recording whose audio was never written); the
// hangup then says recording_pending false. Recordings open in this process are refused.
func (s *Spool) RaiseNextSequence(callID string, seq int64) (it SpoolItem, ok bool, err error) {
	if !callIDPattern.MatchString(callID) {
		return SpoolItem{}, false, fmt.Errorf("%w: %q", ErrInvalidCallID, callID)
	}
	if s.isActive(callID) {
		return SpoolItem{}, false, fmt.Errorf("recording: %s is recording in this process", callID)
	}
	it, err = s.load(callID)
	if errors.Is(err, os.ErrNotExist) {
		return SpoolItem{}, false, nil
	}
	if err != nil {
		return SpoolItem{}, false, err
	}
	if (it.State == StateRecording || it.State == StateClosed) && !exists(s.wavPath(callID)) && !exists(s.tmpWavPath(callID)) {
		return it, false, nil // the scan deletes it without a callback
	}
	if it.NextSequence < seq {
		it.NextSequence = seq
		if err := s.save(it); err != nil {
			return it, true, err
		}
	}
	return it, true, nil
}

// removeAudio deletes an uploaded item's audio, keeping its metadata.
func (s *Spool) removeAudio(callID string) error {
	if err := removeIfExists(s.wavPath(callID)); err != nil {
		return err
	}
	if err := removeIfExists(s.tmpWavPath(callID)); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// remove deletes an uploaded item: audio first, then metadata, so a crash in between
// leaves metadata without audio, which the start-up scan deletes.
func (s *Spool) remove(callID string) error {
	if err := removeIfExists(s.wavPath(callID)); err != nil {
		return err
	}
	if err := removeIfExists(s.tmpWavPath(callID)); err != nil {
		return err
	}
	if err := removeIfExists(s.metaPath(callID)); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// moveFailed moves an item's files to the failed/ subdirectory, out of the scan.
func (s *Spool) moveFailed(callID string) error {
	dst := filepath.Join(s.dir, FailedDir)
	for _, name := range []string{callID + wavSuffix, callID + wavSuffix + tmpSuffix, callID + metaSuffix} {
		err := os.Rename(filepath.Join(s.dir, name), filepath.Join(dst, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := syncDir(dst); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// markFailed gives an item up: its audio goes to failed/ and its metadata, in state
// failed with the reason, stays in the spool until the failed recording callback is
// settled (then moveFailed). It returns the failed item; on error the item is still
// returned, for the callback.
func (s *Spool) markFailed(it SpoolItem, reason callbacks.RecordingFailureReason, cause error) (SpoolItem, error) {
	it.givenUp = it.State != StateFailed
	it.State, it.FailureReason = StateFailed, reason
	if it.FailedAt.IsZero() {
		it.FailedAt = s.clock.Now()
	}
	if cause != nil {
		it.LastError = truncate(cause.Error(), maxLastError)
	}
	dst := filepath.Join(s.dir, FailedDir)
	for _, name := range []string{it.CallID + wavSuffix, it.CallID + wavSuffix + tmpSuffix} {
		err := os.Rename(filepath.Join(s.dir, name), filepath.Join(dst, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return it, err
		}
	}
	if err := syncDir(dst); err != nil {
		return it, err
	}
	if err := s.save(it); err != nil {
		return it, err
	}
	return it, syncDir(s.dir)
}

func (s *Spool) activate(callID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.active[callID]; ok {
		return false
	}
	s.active[callID] = nil
	return true
}

func (s *Spool) setRecorder(callID string, r *Recorder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[callID] = r
}

// recorder returns the call's Recorder while it is recording or finalising, else nil.
func (s *Spool) recorder(callID string) *Recorder {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[callID]
}

func (s *Spool) deactivate(callID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, callID)
}

func (s *Spool) isActive(callID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.active[callID]
	return ok
}

// waitFinal waits for the call's Recorder, if it has one in this process, to finalise
// the recording and returns its result. ok is false when there is no Recorder.
func (s *Spool) waitFinal(callID string) (it SpoolItem, ok bool, err error) {
	r := s.recorder(callID)
	if r == nil {
		return SpoolItem{}, false, nil
	}
	it, err = r.Wait()
	return it, true, err
}

// repair loads a recording that is not (known to be) finalised and completes it as the
// start-up scan would. The caller serialises it with Scan.
func (s *Spool) repair(callID string) (SpoolItem, error) {
	it, err := s.load(callID)
	if err != nil {
		return it, err
	}
	it, ok, err := s.recover(it, exists(s.wavPath(callID)), exists(s.tmpWavPath(callID)))
	if err == nil && !ok {
		err = errors.New("recording: audio file missing")
	}
	return it, err
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Scan recovers the spool after a restart and returns every item ready for upload,
// oldest first. Recordings open in this process are skipped. It:
//
//   - deletes half-written metadata temp files (<id>.json.tmp);
//   - completes items whose call never closed: the header of <id>.wav.tmp is fixed from
//     its data length (cut to whole sample frames), the SHA-256 computed, the file
//     renamed to <id>.wav and the metadata marked closed (Repaired) and Truncated;
//   - completes metadata still marked recording when <id>.wav exists (crash between
//     the rename and the metadata update at Close);
//   - returns uploaded items (object stored, callback not yet settled) as they are,
//     deleting audio left over by a crash just after the upload;
//   - deletes metadata without audio (an upload finished but deletion was cut short,
//     or the audio file was never created) and audio temp files without metadata;
//   - moves unreadable metadata, with its audio, to failed/;
//   - leaves complete audio without metadata in place, logged, so no audio is lost.
func (s *Spool) Scan() ([]SpoolItem, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("recording: scanning spool: %w", err)
	}
	type files struct{ meta, wav, tmpWav bool }
	byID := map[string]*files{}
	get := func(id string) *files {
		f, ok := byID[id]
		if !ok {
			f = &files{}
			byID[id] = f
		}
		return f
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, metaSuffix+tmpSuffix):
			if id := strings.TrimSuffix(name, metaSuffix+tmpSuffix); !s.isActive(id) {
				s.log.Warn("recording spool: removing half-written metadata", "file", name)
				_ = os.Remove(filepath.Join(s.dir, name))
			}
		case strings.HasSuffix(name, wavSuffix+tmpSuffix):
			get(strings.TrimSuffix(name, wavSuffix+tmpSuffix)).tmpWav = true
		case strings.HasSuffix(name, metaSuffix):
			get(strings.TrimSuffix(name, metaSuffix)).meta = true
		case strings.HasSuffix(name, wavSuffix):
			get(strings.TrimSuffix(name, wavSuffix)).wav = true
		}
	}
	var items []SpoolItem
	for id, f := range byID {
		if !callIDPattern.MatchString(id) || s.isActive(id) {
			continue
		}
		log := s.log.With("call_id", id)
		if !f.meta {
			if f.tmpWav {
				log.Warn("recording spool: removing audio temp file without metadata")
				_ = os.Remove(s.tmpWavPath(id))
			}
			if f.wav {
				log.Error("recording spool: audio without metadata left in place; it cannot be uploaded")
			}
			continue
		}
		it, err := s.load(id)
		if err != nil {
			log.Error("recording spool: unreadable metadata, moving to failed/", "error", err)
			_ = s.moveFailed(id)
			continue
		}
		it, ok, err := s.recover(it, f.wav, f.tmpWav)
		if err != nil {
			log.Error("recording spool: recovery failed, giving up", "error", err)
			if it, err = s.markFailed(it, callbacks.RecordingAudioLost, err); err != nil {
				log.Error("recording spool: marking failed; moving to failed/", "error", err)
				_ = s.moveFailed(id)
				continue
			}
			ok = true
		}
		if ok {
			if it.ownerUnknown() && it.State != StateUploaded && it.State != StateFailed {
				log.Warn("recording spool: item has no stored bucket owner (spooled before the upgrade); "+
					"its upload uses the owner configured now for its bucket, if any",
					"consumer", it.Consumer, "bucket", it.Bucket)
			}
			items = append(items, it)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].CallID < items[j].CallID
	})
	return items, nil
}

// recover brings one item with metadata to the closed state; ok is false when it has no
// audio and was deleted.
func (s *Spool) recover(it SpoolItem, hasWAV, hasTmp bool) (SpoolItem, bool, error) {
	id := it.CallID
	switch {
	case it.State == StateFailed:
		if hasWAV || hasTmp { // a crash while giving up: finish moving the audio
			it, err := s.markFailed(it, it.FailureReason, nil)
			return it, true, err
		}
		return it, true, nil
	case it.State == StateUploaded:
		if hasWAV || hasTmp {
			if err := s.removeAudio(id); err != nil {
				return it, false, err
			}
		}
		return it, true, nil
	case hasWAV:
		if hasTmp {
			_ = os.Remove(s.tmpWavPath(id))
		}
		if it.State == StateClosed && it.SHA256 != "" {
			st, err := os.Stat(s.wavPath(id))
			if err != nil {
				return it, false, err
			}
			if st.Size() == it.SizeBytes {
				return it, true, nil
			}
		}
		// Closed on disk but the metadata was not updated: derive it from the file.
		if err := s.completeFromFile(&it, s.wavPath(id)); err != nil {
			return it, false, err
		}
		return it, true, s.save(it)
	case hasTmp:
		if _, err := finalizeWAV(s.tmpWavPath(id), -1); err != nil {
			return it, false, err
		}
		if err := s.completeFromFile(&it, s.tmpWavPath(id)); err != nil {
			return it, false, err
		}
		if err := os.Rename(s.tmpWavPath(id), s.wavPath(id)); err != nil {
			return it, false, err
		}
		if err := syncDir(s.dir); err != nil {
			return it, false, err
		}
		// The recording never finalised: the process died while recording (the call
		// outlived the recorder, and the audio still in the write buffer is lost) or
		// finalising failed. Either way the file is not known to cover the whole call.
		it.Repaired, it.Truncated = true, true
		s.log.Warn("recording spool: repaired recording whose call never closed",
			"call_id", id, "duration_ms", it.DurationMS)
		return it, true, s.save(it)
	default:
		// The audio is gone (or was never created): the recording is lost, and the
		// failed recording callback says so.
		s.log.Error("recording spool: metadata without audio; giving up", "call_id", id)
		it, err := s.markFailed(it, callbacks.RecordingAudioLost, errors.New("audio file missing from the spool"))
		return it, err == nil, err
	}
}

// completeFromFile fills the size, hash, duration and end time from a finished file.
func (s *Spool) completeFromFile(it *SpoolItem, path string) error {
	sum, size, err := hashFile(path)
	if err != nil {
		return err
	}
	d := durationOf(size - HeaderSize)
	it.State = StateClosed
	it.SHA256, it.SizeBytes, it.DurationMS = sum, size, d.Milliseconds()
	if it.EndedAt.IsZero() {
		it.EndedAt = it.StartedAt.Add(d)
	}
	if it.ClosedAt.IsZero() {
		it.ClosedAt = s.clock.Now()
	}
	return nil
}

// finalizeWAV writes the final header of a WAV file and fsyncs it. dataLen < 0 means
// "derive it from the file size": the data is cut to whole sample frames and a file
// shorter than a header gets an empty data chunk. It returns the data length.
func finalizeWAV(path string, dataLen int64) (int64, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: path built from a validated call id inside the spool
	if err != nil {
		return 0, err
	}
	n, err := finalizeOpen(f, dataLen)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

func finalizeOpen(f *os.File, dataLen int64) (int64, error) {
	if dataLen < 0 {
		st, err := f.Stat()
		if err != nil {
			return 0, err
		}
		dataLen = max(st.Size()-HeaderSize, 0)
		dataLen -= dataLen % BlockAlign
		dataLen = min(dataLen, maxDataSize-maxDataSize%BlockAlign)
	}
	if err := f.Truncate(HeaderSize + dataLen); err != nil {
		return 0, err
	}
	h := wavHeader(dataLen)
	if _, err := f.WriteAt(h[:], 0); err != nil {
		return 0, err
	}
	return dataLen, f.Sync()
}

// hashFile returns the lower-case hex SHA-256 and size of a file.
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path built from a validated call id inside the spool
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// callbackAge bounds the re-emission of the recording callback: the age of the item
// (uploaded) or the time since it was given up (failed).
func (it SpoolItem) callbackAge(now time.Time) time.Duration {
	if it.State == StateFailed && !it.FailedAt.IsZero() {
		return now.Sub(it.FailedAt)
	}
	return it.age(now)
}

// age is how long the item has been complete in the spool; it bounds upload retries.
func (it SpoolItem) age(now time.Time) time.Duration {
	ref := it.ClosedAt
	if ref.IsZero() {
		ref = it.CreatedAt
	}
	return now.Sub(ref)
}
