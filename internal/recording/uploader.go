package recording

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
)

// Uploader defaults.
const (
	DefaultMaxSpoolAge    = 168 * time.Hour
	DefaultInitialBackoff = time.Second
	DefaultMaxBackoff     = 5 * time.Minute
	DefaultWorkers        = 4
	DefaultAttemptTimeout = 10 * time.Minute
	maxLastError          = 512
)

// CallbackSink is what the Uploader needs from the callback dispatcher
// (*callbacks.Dispatcher implements it). Before each recording callback it re-applies
// the call's stored URLs and next sequence with BeginCall, so the callback carries the
// stored sequence even after a restart, and releases the call with EndCall afterwards.
type CallbackSink interface {
	BeginCall(callID string, cfg callbacks.CallConfig)
	Emit(ev callbacks.Event)
	EndCall(callID string) int64
}

// UploaderOptions configure an Uploader. Spool, Store and Callbacks are required.
type UploaderOptions struct {
	Spool     *Spool
	Store     ObjectStore
	Callbacks CallbackSink
	// MaxSpoolAge is how long after a recording closed its upload is retried before it
	// is given up (default 168 h; config RecordingMaxSpoolAge).
	MaxSpoolAge time.Duration
	// InitialBackoff and MaxBackoff bound the exponential back-off between attempts of
	// one item (default 1 s doubling to 5 min, with jitter).
	InitialBackoff, MaxBackoff time.Duration
	// Workers is the number of concurrent uploads (default 4).
	Workers int
	// AttemptTimeout bounds one Put (default 10 min).
	AttemptTimeout time.Duration
	Clock          Clock
	// Rand returns a value in [0, 1) for back-off jitter.
	Rand     func() float64
	Observer Observer
	Logger   *slog.Logger
}

// Uploader moves closed recordings from the spool to the object store and queues their
// recording callbacks. Create it with NewUploader, call Run once, and hand it every
// closed recording with Enqueue. It is safe for concurrent use.
type Uploader struct {
	o   UploaderOptions
	log *slog.Logger

	diskMu sync.Mutex // serialises the start-up scan with Enqueue's metadata writes

	mu      sync.Mutex
	entries map[string]*entry
	wake    chan struct{}
}

type entry struct {
	item     SpoolItem
	due      time.Time
	inFlight bool
	// finalising: a closing item waiting for its recorder's finalisation.
	finalising bool
}

type outcome int

const (
	outcomeDone outcome = iota
	outcomeRetry
	outcomeCancelled
)

type result struct {
	item    SpoolItem
	outcome outcome
	due     time.Time
}

// NewUploader checks the options and returns an Uploader.
func NewUploader(o UploaderOptions) (*Uploader, error) {
	switch {
	case o.Spool == nil:
		return nil, errors.New("recording: UploaderOptions.Spool is required")
	case o.Store == nil:
		return nil, errors.New("recording: UploaderOptions.Store is required")
	case o.Callbacks == nil:
		return nil, errors.New("recording: UploaderOptions.Callbacks is required")
	}
	if o.MaxSpoolAge <= 0 {
		o.MaxSpoolAge = DefaultMaxSpoolAge
	}
	if o.InitialBackoff <= 0 {
		o.InitialBackoff = DefaultInitialBackoff
	}
	if o.MaxBackoff < o.InitialBackoff {
		o.MaxBackoff = max(DefaultMaxBackoff, o.InitialBackoff)
	}
	if o.Workers <= 0 {
		o.Workers = DefaultWorkers
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultAttemptTimeout
	}
	if o.Clock == nil {
		o.Clock = realClock{}
	}
	if o.Rand == nil {
		o.Rand = rand.Float64
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Uploader{o: o, log: o.Logger, entries: map[string]*entry{}, wake: make(chan struct{}, 1)}, nil
}

// Enqueue queues a recording for upload. It may be called before Run.
//
// A closing item (straight from Recorder.Close) costs no disk I/O here, so the call actor
// can enqueue it: the Uploader waits for the recorder's finalisation on its own
// goroutine, then persists the final metadata with the NextSequence given here and
// uploads it. If the finalisation failed the file is repaired as at start-up, or given
// up (GaveUp) when that fails too.
//
// A closed item has its metadata persisted (picking up a NextSequence set after Close)
// before Enqueue returns. An item already queued keeps its place; only its NextSequence
// is raised.
func (u *Uploader) Enqueue(it SpoolItem) error {
	closing := it.State == StateClosing
	check := it
	if closing {
		check.State = StateClosed
	}
	if err := check.validate(); err != nil || check.State != StateClosed {
		return fmt.Errorf("recording: enqueue %s: not a closed spool item", it.CallID)
	}
	if closing {
		u.mu.Lock()
		if e, ok := u.entries[it.CallID]; ok {
			e.item.NextSequence = max(e.item.NextSequence, it.NextSequence)
			u.mu.Unlock()
			return nil
		}
		u.entries[it.CallID] = &entry{item: it, finalising: true}
		u.mu.Unlock()
		go u.awaitFinal(it.CallID)
		return nil
	}
	u.diskMu.Lock()
	defer u.diskMu.Unlock()
	u.mu.Lock()
	if e, ok := u.entries[it.CallID]; ok {
		defer u.mu.Unlock()
		if !e.inFlight && !e.finalising && it.NextSequence > e.item.NextSequence {
			// Saved under the lock: Run cannot hand the item to a worker meanwhile.
			e.item.NextSequence = it.NextSequence
			return u.o.Spool.save(e.item)
		}
		e.item.NextSequence = max(e.item.NextSequence, it.NextSequence)
		return nil
	}
	u.mu.Unlock()
	if err := u.o.Spool.save(it); err != nil {
		return fmt.Errorf("recording: enqueue %s: %w", it.CallID, err)
	}
	u.add(it, u.o.Clock.Now())
	u.reportSize()
	u.signal()
	return nil
}

// awaitFinal waits for a closing recording to be finalised, persists its metadata with
// the latest NextSequence and makes it ready for upload.
func (u *Uploader) awaitFinal(callID string) {
	final, err := u.o.Spool.finalised(callID)
	log := u.log.With("call_id", callID)
	if err != nil && final.State != StateClosed {
		log.Error("recording: could not complete the recording file, giving up", "err", err)
		u.mu.Lock()
		e := u.entries[callID]
		delete(u.entries, callID)
		u.mu.Unlock()
		if e != nil {
			if final.CallID == "" {
				final = e.item
			}
			u.diskMu.Lock()
			u.giveUp(final, err)
			u.diskMu.Unlock()
		}
		u.reportSize()
		return
	}
	if err != nil {
		log.Warn("recording: uploading truncated audio", "err", err)
	}
	u.diskMu.Lock()
	defer u.diskMu.Unlock()
	for {
		u.mu.Lock()
		e := u.entries[callID]
		if e == nil {
			u.mu.Unlock()
			return
		}
		seq := max(final.NextSequence, e.item.NextSequence)
		u.mu.Unlock()
		final.NextSequence = seq
		if serr := u.o.Spool.save(final); serr != nil {
			log.Error("recording: saving metadata", "err", serr)
		}
		u.mu.Lock()
		if e.item.NextSequence > seq { // raised by Enqueue meanwhile: save again
			u.mu.Unlock()
			continue
		}
		e.item, e.finalising, e.due = final, false, u.o.Clock.Now()
		u.mu.Unlock()
		break
	}
	u.reportSize()
	u.signal()
}

// Uploading reports whether a recording is waiting for, or being, uploaded.
func (u *Uploader) Uploading(callID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, ok := u.entries[callID]
	return ok
}

// Pending returns the number of items waiting for, or being, uploaded.
func (u *Uploader) Pending() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.entries)
}

func (u *Uploader) add(it SpoolItem, due time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.entries[it.CallID]; !ok {
		u.entries[it.CallID] = &entry{item: it, due: due}
	}
}

func (u *Uploader) signal() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *Uploader) reportSize() {
	if u.o.Observer == nil {
		return
	}
	u.mu.Lock()
	n, size := len(u.entries), int64(0)
	for _, e := range u.entries {
		size += e.item.SizeBytes
	}
	u.mu.Unlock()
	u.o.Observer.SpoolSize(n, size)
}

// Run scans the spool, then uploads until ctx is done. It returns ctx.Err() after
// in-flight attempts have finished, or an error if the spool cannot be scanned.
func (u *Uploader) Run(ctx context.Context) error {
	u.diskMu.Lock()
	items, err := u.o.Spool.Scan()
	u.diskMu.Unlock()
	if err != nil {
		return err
	}
	now := u.o.Clock.Now()
	for _, it := range items {
		u.add(it, now)
	}
	if len(items) > 0 {
		u.log.Info("recording spool: resuming uploads", "items", len(items))
	}
	u.reportSize()

	results := make(chan result)
	inFlight := 0
	for {
		if ctx.Err() != nil {
			for ; inFlight > 0; inFlight-- {
				u.settle(<-results)
			}
			return ctx.Err()
		}
		now := u.o.Clock.Now()
		for inFlight < u.o.Workers {
			e := u.next(now, true)
			if e == nil {
				break
			}
			e.inFlight = true
			inFlight++
			go func(it SpoolItem) { results <- u.attempt(ctx, it) }(e.item)
		}
		var sleepDone chan struct{}
		cancelSleep := func() {}
		if inFlight < u.o.Workers {
			if e := u.next(now, false); e != nil {
				var sctx context.Context
				sctx, cancelSleep = context.WithCancel(ctx)
				sleepDone = make(chan struct{})
				d := e.due.Sub(now)
				go func() {
					defer close(sleepDone)
					_ = u.o.Clock.Sleep(sctx, d)
				}()
			}
		}
		select {
		case r := <-results:
			inFlight--
			u.settle(r)
		case <-u.wake:
		case <-sleepDone:
		case <-ctx.Done():
		}
		cancelSleep()
		if sleepDone != nil {
			<-sleepDone
		}
	}
}

// next returns the idle entry with the earliest due time (only a due one when dueOnly).
func (u *Uploader) next(now time.Time, dueOnly bool) *entry {
	u.mu.Lock()
	defer u.mu.Unlock()
	var best *entry
	for _, e := range u.entries {
		if e.inFlight || e.finalising || (dueOnly && e.due.After(now)) {
			continue
		}
		if best == nil || e.due.Before(best.due) ||
			(e.due.Equal(best.due) && e.item.CallID < best.item.CallID) {
			best = e
		}
	}
	return best
}

// settle applies an attempt's outcome to the queue.
func (u *Uploader) settle(r result) {
	u.mu.Lock()
	e := u.entries[r.item.CallID]
	switch r.outcome {
	case outcomeDone:
		delete(u.entries, r.item.CallID)
	case outcomeRetry, outcomeCancelled:
		if e != nil {
			seq := max(e.item.NextSequence, r.item.NextSequence)
			e.item, e.inFlight = r.item, false
			e.item.NextSequence = seq
			if r.outcome == outcomeRetry {
				e.due = r.due
			}
		}
	}
	u.mu.Unlock()
	if r.outcome == outcomeDone {
		u.reportSize()
	}
}

// attempt makes one upload attempt for it.
func (u *Uploader) attempt(ctx context.Context, it SpoolItem) result {
	s := u.o.Spool
	log := u.log.With("consumer", it.Consumer, "call_id", it.CallID, "bucket", it.Bucket, "key", it.Key)
	f, err := os.Open(s.wavPath(it.CallID))
	if err != nil {
		log.Error("recording upload: audio file missing, giving up", "err", err)
		u.giveUp(it, err)
		return result{item: it, outcome: outcomeDone}
	}
	actx, cancel := context.WithTimeout(ctx, u.o.AttemptTimeout)
	err = u.o.Store.Put(actx, Object{
		Location: it.Location(), ContentType: ContentType, Size: it.SizeBytes, SHA256: it.SHA256,
	}, f)
	cancel()
	_ = f.Close()
	now := u.o.Clock.Now()
	if err != nil {
		if ctx.Err() != nil {
			return result{item: it, outcome: outcomeCancelled}
		}
		it.Attempts++
		if it.FirstFailureAt.IsZero() {
			it.FirstFailureAt = now
		}
		it.LastError = truncate(err.Error(), maxLastError)
		if u.o.Observer != nil {
			u.o.Observer.UploadFailed(it, err)
		}
		if it.age(now) >= u.o.MaxSpoolAge {
			log.Error("recording upload: giving up after maximum spool age",
				"attempts", it.Attempts, "age", it.age(now), "err", err)
			u.giveUp(it, err)
			return result{item: it, outcome: outcomeDone}
		}
		if serr := s.save(it); serr != nil {
			log.Error("recording upload: saving metadata", "err", serr)
		}
		delay := u.backoff(it.Attempts)
		log.Warn("recording upload failed; will retry", "attempts", it.Attempts, "retry_in", delay, "err", err)
		return result{item: it, outcome: outcomeRetry, due: now.Add(delay)}
	}

	// Stored: queue the callback with the stored sequence, then delete local files.
	u.o.Callbacks.BeginCall(it.CallID, callbacks.CallConfig{URLs: it.CallbackURLs, NextSequence: it.NextSequence})
	u.o.Callbacks.Emit(it.callback(now))
	u.o.Callbacks.EndCall(it.CallID)
	if err := s.remove(it.CallID); err != nil {
		log.Error("recording upload: removing local files", "err", err)
	}
	attempts := it.Attempts + 1
	log.Info("recording uploaded", "attempts", attempts, "size_bytes", it.SizeBytes)
	if u.o.Observer != nil {
		u.o.Observer.Uploaded(it, attempts, it.age(now))
	}
	return result{item: it, outcome: outcomeDone}
}

func (u *Uploader) giveUp(it SpoolItem, err error) {
	if merr := u.o.Spool.moveFailed(it.CallID); merr != nil {
		u.log.Error("recording upload: moving to failed/", "call_id", it.CallID, "err", merr)
	}
	if u.o.Observer != nil {
		u.o.Observer.GaveUp(it, err)
	}
}

// backoff returns the delay after the n-th failed attempt: InitialBackoff doubling up to
// MaxBackoff, then scaled by a jitter factor in [0.5, 1).
func (u *Uploader) backoff(n int) time.Duration {
	d := u.o.InitialBackoff
	for i := 1; i < n && d < u.o.MaxBackoff; i++ {
		d *= 2
	}
	d = min(d, u.o.MaxBackoff)
	return time.Duration(float64(d) * (0.5 + u.o.Rand()/2))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
