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

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/urlpolicy"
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
// EmitNotify must call done exactly once with the event's final outcome; the item's
// metadata stays in the spool until that outcome is settled.
type CallbackSink interface {
	BeginCall(callID string, cfg callbacks.CallConfig)
	EmitNotify(ev callbacks.Event, done func(callbacks.Result))
	EndCall(callID string) int64
}

// UploaderOptions configure an Uploader. Spool, Store and Callbacks are required.
type UploaderOptions struct {
	Spool     *Spool
	Store     ObjectStore
	Callbacks CallbackSink
	// MaxSpoolAge is how long after a recording closed its upload is retried before it
	// is given up (default 168 h; config RecordingMaxSpoolAge). It also bounds the
	// recording callback, across restarts: once the object is stored, the callback is
	// re-emitted (same event_id and sequence) after each transient drop (retries
	// exhausted, queue full) and at every start-up until it is settled, but not after the
	// item's age reaches MaxSpoolAge (for a failed recording's callback: MaxSpoolAge
	// after it was given up); it is then abandoned and its metadata moved to failed/.
	// Each process emits a pending callback at least once whatever its age.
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
	// TracerProvider makes a recording.upload client span per attempt (ADR 0034); nil
	// means no tracing.
	TracerProvider trace.TracerProvider
	// CallbackURLAllowed, if set, checks each per-call callback URL of an item resumed
	// from the spool at start-up against the consumer's current allowed prefixes
	// (urlpolicy, as at call time): an item outlives configuration changes and the spool
	// is trusted for its shape only, so a URL that fails is dropped and the recording
	// callback goes to the consumer's configured URL (ADR 0042 item 11). nil checks
	// nothing (tests).
	CallbackURLAllowed func(consumer core.ConsumerID, url string) bool
}

// Uploader moves closed recordings from the spool to the object store and queues their
// recording callbacks. Create it with NewUploader, call Run once, hand it every closed
// recording with Enqueue, and shut it down with Stop. It is safe for concurrent use.
type Uploader struct {
	o      UploaderOptions
	log    *slog.Logger
	tracer trace.Tracer

	diskMu sync.Mutex // serialises the start-up scan with Enqueue's metadata writes

	mu      sync.Mutex
	entries map[string]*entry
	wake    chan struct{}

	// Shutdown (Stop). running, stopped and finished are guarded by mu.
	stopping       chan struct{}      // closed by Stop: no new attempt starts
	attemptCtx     context.Context    // parent of every attempt's context besides Run's
	cancelAttempts context.CancelFunc // called when Stop's ctx ends
	runDone        chan struct{}      // closed when Run returns
	stopOnce       sync.Once
	running        bool // Run was called
	stopped        bool // Stop was called: Run refuses to start
	finished       bool // Stop is waiting for, or has seen, the end of every goroutine
	// bg counts the goroutines the Uploader starts besides Run's own workers
	// (awaitFinal, callbackDone). Add is only called under mu while !finished.
	bg sync.WaitGroup
}

type entry struct {
	item     SpoolItem
	due      time.Time
	inFlight bool
	// finalising: a closing item waiting for its recorder's finalisation.
	finalising bool
	// awaiting: the recording callback is in the dispatcher, waiting for its outcome.
	awaiting bool
	// emits counts recording callback emissions in this process.
	emits int
}

type outcome int

const (
	outcomeDone outcome = iota
	outcomeRetry
	outcomeCancelled
	// outcomeCallback: the callback was emitted; the entry waits for its outcome.
	outcomeCallback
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
	actx, cancel := context.WithCancel(context.Background())
	return &Uploader{
		o: o, log: o.Logger, tracer: telemetry.Tracer(o.TracerProvider), entries: map[string]*entry{}, wake: make(chan struct{}, 1),
		stopping: make(chan struct{}), attemptCtx: actx, cancelAttempts: cancel,
		runDone: make(chan struct{}),
	}, nil
}

// goLocked starts f on a goroutine that Stop waits for, and reports whether it did:
// once Stop has seen every goroutine end it starts nothing more. u.mu must be held.
func (u *Uploader) goLocked(f func()) bool {
	if u.finished {
		return false
	}
	u.bg.Add(1)
	go func() {
		defer u.bg.Done()
		f()
	}()
	return true
}

// Stop shuts the Uploader down: no new attempt starts, and attempts in flight may finish
// until ctx ends, when they are cancelled (their items stay in the spool for the next
// start). Stop returns once Run has returned and every goroutine the Uploader started has
// finished: ctx.Err() if attempts had to be cancelled, else nil. Recording callback
// outcomes reported after Stop are applied on the reporting goroutine (the dispatcher's),
// so they too are done when the dispatcher's Close returns. Run called after Stop returns
// at once. Stop may be called more than once.
func (u *Uploader) Stop(ctx context.Context) error {
	u.mu.Lock()
	running := u.running
	u.stopped = true
	u.mu.Unlock()
	u.stopOnce.Do(func() { close(u.stopping) })
	var err error
	if running {
		select {
		case <-u.runDone:
		case <-ctx.Done():
			err = ctx.Err()
			u.cancelAttempts()
			<-u.runDone
		}
	}
	u.mu.Lock()
	u.finished = true
	u.mu.Unlock()
	u.bg.Wait()
	return err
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
		callID := it.CallID
		if u.goLocked(func() { u.awaitFinal(callID) }) {
			u.entries[callID] = &entry{item: it, finalising: true}
		} else {
			// Stopped: the recording stays in the spool, completed by the next start's scan.
			u.log.Info("recording: closed after the uploader stopped; left for the next start", "call_id", callID)
		}
		u.mu.Unlock()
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
	log := u.log.With("call_id", callID)
	final, _, err := u.o.Spool.waitFinal(callID)
	truncated := final.Truncated
	if final.State != StateClosed {
		// Finalisation failed, or finished before Enqueue: (re)load and complete it from
		// disk, serialised with the start-up scan, which may have done it already.
		u.diskMu.Lock()
		repaired, rerr := u.o.Spool.repair(callID)
		u.diskMu.Unlock()
		if rerr == nil && repaired.givenUp {
			// Nothing left to repair: the repair gave the recording up (audio lost).
			log.Error("recording: audio file lost; giving up", "error", err)
			if u.o.Observer != nil {
				u.o.Observer.GaveUp(repaired, errors.Join(err, errors.New(repaired.LastError)))
			}
			final, err = repaired, nil
		} else if rerr == nil {
			if err != nil {
				log.Warn("recording: finalisation failed; recording repaired", "error", err)
			}
			repaired.Truncated = repaired.Truncated || truncated
			final, err = repaired, nil
		} else {
			final, err = repaired, errors.Join(err, rerr)
		}
	}
	if err != nil && final.State != StateClosed {
		log.Error("recording: could not complete the recording file, giving up", "error", err)
		u.mu.Lock()
		e := u.entries[callID]
		if e != nil {
			if final.CallID == "" {
				final = e.item
			}
			final.NextSequence = max(final.NextSequence, e.item.NextSequence)
		}
		u.mu.Unlock()
		if e == nil {
			return
		}
		// The failed recording callback is emitted like an uploaded one (attempt).
		u.diskMu.Lock()
		failed := u.giveUp(final, callbacks.RecordingAudioLost, err)
		u.diskMu.Unlock()
		u.mu.Lock()
		failed.NextSequence = max(failed.NextSequence, e.item.NextSequence)
		e.item, e.finalising, e.due = failed, false, u.o.Clock.Now()
		u.mu.Unlock()
		u.reportSize()
		u.signal()
		return
	}
	if err != nil || final.Truncated {
		log.Warn("recording: audio truncated by a write error; uploading what was written",
			"consumer", string(final.Consumer), "duration_ms", final.DurationMS, "error", err)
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
			log.Error("recording: saving metadata", "error", serr)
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

// Uploading reports whether a recording is waiting for, or being, uploaded, or its
// recording callback is not yet settled.
func (u *Uploader) Uploading(callID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, ok := u.entries[callID]
	return ok
}

// Pending returns the number of items waiting for, or being, uploaded, or whose
// recording callback is not yet settled.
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
	n, size := 0, int64(0)
	for _, e := range u.entries {
		if e.item.State != StateUploaded && e.item.State != StateFailed {
			n++
			size += e.item.SizeBytes
		}
	}
	u.mu.Unlock()
	u.o.Observer.SpoolSize(n, size)
}

// Run scans the spool, then uploads until Stop is called or ctx is done. Cancelling ctx
// also cancels the attempts in flight; Stop lets them finish (see Stop). Run returns
// after in-flight attempts have ended: nil after Stop, ctx.Err() when ctx ended, or an
// error if the spool cannot be scanned or Run was already called.
func (u *Uploader) Run(ctx context.Context) error {
	u.mu.Lock()
	if u.running || u.stopped {
		u.mu.Unlock()
		return errors.New("recording: Uploader.Run called twice or after Stop")
	}
	u.running = true
	u.mu.Unlock()
	defer close(u.runDone)
	// Attempts end when ctx does, or when Stop's ctx does (cancelAttempts).
	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(u.attemptCtx, cancel)()

	u.diskMu.Lock()
	items, err := u.o.Spool.Scan()
	u.diskMu.Unlock()
	if err != nil {
		return err
	}
	now := u.o.Clock.Now()
	for _, it := range items {
		it.CallbackURLs = u.resumedURLs(it)
		if it.givenUp && u.o.Observer != nil {
			u.o.Observer.GaveUp(it, errors.New(it.LastError)) // given up by this scan
		}
		u.add(it, now)
	}
	if len(items) > 0 {
		u.log.Info("recording spool: resuming uploads", "items", len(items))
	}
	u.reportSize()

	results := make(chan result)
	inFlight := 0
	for {
		if ctx.Err() != nil || u.isStopping() {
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
			go func(it SpoolItem) { results <- u.safeAttempt(actx, it) }(e.item)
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
		case <-u.stopping:
		}
		cancelSleep()
		if sleepDone != nil {
			<-sleepDone
		}
	}
}

// resumedURLs returns the per-call callback URLs of a resumed item that the consumer's
// current allowed prefixes still accept (CallbackURLAllowed); a refused URL is dropped
// with a log line, so its event goes to the consumer's configured URL.
func (u *Uploader) resumedURLs(it SpoolItem) callbacks.CallbackURLs {
	urls := it.CallbackURLs
	if u.o.CallbackURLAllowed == nil {
		return urls
	}
	for _, f := range []*string{&urls.Default, &urls.Ringing, &urls.Answer, &urls.Hangup, &urls.Recording, &urls.InboundStatus} {
		if *f != "" && !u.o.CallbackURLAllowed(it.Consumer, *f) { // guard:M67
			u.log.Warn("recording spool: stored callback URL outside the consumer's allowed prefixes; dropped",
				"call_id", it.CallID, "consumer", string(it.Consumer), "url", urlpolicy.Redact(*f))
			*f = ""
		}
	}
	return urls
}

func (u *Uploader) isStopping() bool {
	select {
	case <-u.stopping:
		return true
	default:
		return false
	}
}

// next returns the idle entry with the earliest due time (only a due one when dueOnly).
func (u *Uploader) next(now time.Time, dueOnly bool) *entry {
	u.mu.Lock()
	defer u.mu.Unlock()
	var best *entry
	for _, e := range u.entries {
		if e.inFlight || e.finalising || e.awaiting || (dueOnly && e.due.After(now)) {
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
	case outcomeRetry, outcomeCancelled, outcomeCallback:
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
	if r.outcome == outcomeDone || r.outcome == outcomeCallback {
		u.reportSize()
	}
}

// safeAttempt is attempt with a panic (reading the spool, talking to S3) logged, counted
// (sip_panics_total{component="uploader"}) and taken as a failed attempt (audit DOS-7, ADR
// 0042). Without it the panic would end the process, and a lost result would leave Run
// waiting for it. attempt's own defers close the WAV file and end the span.
func (u *Uploader) safeAttempt(ctx context.Context, it SpoolItem) result {
	return core.Guard(u.log, core.ComponentUploader, "panic in a recording upload attempt",
		func(*core.PanicError) result { return u.afterPanic(it) },
		func() result { return u.attempt(ctx, it) })
}

// errUploadPanic stands for a panic in an upload attempt in the item's metadata and the
// span: the panic value (it may come from the spool or the store) is only logged.
var errUploadPanic = errors.New("recording upload: panic in the upload attempt")

// afterPanic applies the rule of a failed upload attempt to an attempt that panicked
// (review D4): the attempt counts, and once the item is MaxSpoolAge old it gives up and
// the failed recording callback goes out. Otherwise, or when the item only waits for its
// callback, it is retried after the back-off. A panic again while giving up leaves the
// item to that retry (it is marked failed on disk by then, so the retry sends the
// callback).
func (u *Uploader) afterPanic(it SpoolItem) result {
	now := u.o.Clock.Now()
	if it.State == StateUploaded || it.State == StateFailed {
		// Only its callback is left to send: retry that.
		return result{item: it, outcome: outcomeRetry, due: now.Add(u.backoff(max(it.Attempts, 1)))}
	}
	it.Attempts++
	if it.FirstFailureAt.IsZero() {
		it.FirstFailureAt = now
	}
	it.LastError = errUploadPanic.Error()
	retry := result{item: it, outcome: outcomeRetry, due: now.Add(u.backoff(it.Attempts))}
	if it.age(now) < u.o.MaxSpoolAge {
		if serr := u.o.Spool.save(it); serr != nil {
			u.log.Error("recording upload: saving metadata", "call_id", it.CallID, "error", serr)
		}
		return retry
	}
	return core.Guard(u.log, core.ComponentUploader, "panic giving up a recording upload",
		func(*core.PanicError) result { return retry },
		func() result {
			u.log.Error("recording upload: giving up after maximum spool age", "call_id", it.CallID,
				"attempts", it.Attempts, "age", it.age(now), "error", errUploadPanic)
			return u.emitCallback(u.giveUp(it, callbacks.RecordingUploadGaveUp, errUploadPanic), callTrace(it))
		})
}

// attempt makes one upload attempt for it, or emits the recording callback of an item
// already uploaded.
func (u *Uploader) attempt(ctx context.Context, it SpoolItem) result {
	s := u.o.Spool
	// The call's span context, parsed once per attempt. The item's lines belong to the
	// call's trace (ADR 0033), however late they come.
	callSC := callTrace(it)
	log := telemetry.LoggerWithSpan(u.log.With("consumer", it.Consumer, "call_id", it.CallID, "bucket", it.Bucket, "key", it.Key), callSC)
	if it.State == StateUploaded || it.State == StateFailed {
		return u.emitCallback(it, callSC)
	}
	f, err := os.Open(s.wavPath(it.CallID))
	if err != nil {
		log.Error("recording upload: audio file missing, giving up", "error", err)
		return u.emitCallback(u.giveUp(it, callbacks.RecordingAudioLost, err), callSC)
	}
	start := u.o.Clock.Now()
	sc, err := u.put(ctx, it, f, callSC)
	now := u.o.Clock.Now()
	cancelled := err != nil && ctx.Err() != nil
	if ob, ok := u.o.Observer.(UploadAttemptObserver); ok && !cancelled {
		ob.UploadAttempt(it, err == nil, max(now.Sub(start), 0))
	}
	if !sc.IsValid() {
		sc = callSC
	}
	if err != nil {
		if cancelled {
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
				"attempts", it.Attempts, "age", it.age(now), "error", err)
			return u.emitCallback(u.giveUp(it, callbacks.RecordingUploadGaveUp, err), sc)
		}
		if serr := s.save(it); serr != nil {
			log.Error("recording upload: saving metadata", "error", serr)
		}
		delay := u.backoff(it.Attempts)
		log.Warn("recording upload failed; will retry", "attempts", it.Attempts, "retry_in", delay, "error", err)
		return result{item: it, outcome: outcomeRetry, due: now.Add(delay)}
	}

	// Stored: mark the metadata uploaded first, so a crash from here on re-emits the
	// callback instead of re-uploading, then delete the audio and emit the callback.
	attempts := it.Attempts + 1
	it.State, it.UploadedAt = StateUploaded, now
	if err := s.save(it); err != nil {
		// Keep the audio: after a restart the item, still closed on disk, is uploaded
		// again rather than losing its callback.
		log.Error("recording upload: saving metadata; audio kept", "error", err)
	} else if err := s.removeAudio(it.CallID); err != nil {
		log.Error("recording upload: removing audio", "error", err)
	}
	log.Info("recording uploaded", "attempts", attempts, "size_bytes", it.SizeBytes)
	if u.o.Observer != nil {
		u.o.Observer.Uploaded(it, attempts, it.age(now))
	}
	return u.emitCallback(it, sc)
}

// put stores the item's audio from f, in one attempt under its recording.upload span, and
// returns that span's context. f is closed and the span ended when it returns, even on a
// panic (in the store, say: review D4); the span then records errUploadPanic.
func (u *Uploader) put(ctx context.Context, it SpoolItem, f *os.File, callSC trace.SpanContext) (trace.SpanContext, error) {
	defer func() { _ = f.Close() }()
	sctx, span := u.startUploadSpan(ctx, it, callSC)
	spanErr, cancelled := errUploadPanic, false
	defer func() { endUploadSpan(span, spanErr, cancelled) }()
	actx, cancel := context.WithTimeout(sctx, u.o.AttemptTimeout)
	defer cancel()
	err := u.o.Store.Put(actx, Object{
		Location: it.Location(), ContentType: ContentType, Size: it.SizeBytes, SHA256: it.SHA256,
		BucketOwner: it.BucketOwner,
	}, f)
	spanErr, cancelled = err, err != nil && ctx.Err() != nil
	return span.SpanContext(), err
}

// startUploadSpan starts the recording.upload CLIENT span of one attempt: a child of the
// call's span stored in the spool item (so an upload minutes or a restart later stays in
// the call's trace), or a root. callSC is the call's span context (callTrace).
func (u *Uploader) startUploadSpan(ctx context.Context, it SpoolItem, callSC trace.SpanContext) (context.Context, trace.Span) {
	opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient)}
	if callSC.IsValid() {
		ctx = trace.ContextWithRemoteSpanContext(ctx, callSC)
	} else {
		opts = append(opts, trace.WithNewRoot())
	}
	ctx, span := u.tracer.Start(ctx, "recording.upload", opts...)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("call_id", it.CallID),
			attribute.String("consumer", string(it.Consumer)),
			attribute.Int("attempt", it.Attempts+1),
			attribute.Int64("bytes", it.SizeBytes),
		)
	}
	return ctx, span
}

// endUploadSpan ends an attempt's span with its outcome.
func endUploadSpan(span trace.Span, err error, cancelled bool) {
	if span.IsRecording() {
		if err == nil {
			span.SetAttributes(attribute.String("outcome", "ok"))
		} else {
			typ := "store_error"
			switch {
			case errors.Is(err, errUploadPanic):
				typ = "panic"
			case cancelled:
				typ = "cancelled"
			case errors.Is(err, context.DeadlineExceeded):
				typ = "timeout"
			}
			span.SetAttributes(attribute.String("outcome", "failed"), attribute.String("error.type", typ))
			span.SetStatus(codes.Error, typ)
		}
	}
	span.End()
}

// callTrace is the call's span context stored with the item (invalid when none).
func callTrace(it SpoolItem) trace.SpanContext {
	sc, _ := telemetry.ParseTraceParent(it.TraceParent)
	return sc
}

// emitCallback queues the recording callback of an uploaded or failed item with its
// stored event id and sequence, its delivery spans parented on sc (the upload attempt's
// span, or the call's). The entry waits for the dispatcher's outcome (callbackDone).
func (u *Uploader) emitCallback(it SpoolItem, sc trace.SpanContext) result {
	u.mu.Lock()
	if e := u.entries[it.CallID]; e != nil {
		e.awaiting = true
		e.emits++
		// callbackDone may run before settle: it must see the state emitted (a failed
		// item's metadata goes to failed/, an uploaded one's is removed).
		seq := max(e.item.NextSequence, it.NextSequence)
		e.item = it
		e.item.NextSequence = seq
	}
	u.mu.Unlock()
	ev := it.callback(u.o.Clock.Now())
	u.o.Callbacks.BeginCall(it.CallID, callbacks.CallConfig{URLs: it.CallbackURLs, NextSequence: it.NextSequence, Trace: sc})
	u.o.Callbacks.EmitNotify(ev, func(r callbacks.Result) {
		u.mu.Lock()
		started := u.goLocked(func() { u.callbackDone(it.CallID, r) })
		u.mu.Unlock()
		if !started { // after Stop: apply it here, on the dispatcher's goroutine
			u.callbackDone(it.CallID, r)
		}
	})
	u.o.Callbacks.EndCall(it.CallID)
	// The dispatcher numbers the event; it differs from the stored sequence only when it
	// still had events of this call queued. Keep what was sent, for a re-emission.
	if seq := ev.Sequence; seq > 0 && seq != it.NextSequence {
		u.diskMu.Lock()
		u.mu.Lock()
		e := u.entries[it.CallID]
		if e != nil {
			it.NextSequence = seq
			e.item.NextSequence = seq
		}
		u.mu.Unlock()
		if e != nil {
			if err := u.o.Spool.save(it); err != nil {
				u.log.Error("recording callback: saving metadata", "call_id", it.CallID, "error", err)
			}
		}
		u.diskMu.Unlock()
	}
	return result{item: it, outcome: outcomeCallback}
}

// callbackDone applies the dispatcher's outcome for a recording callback: a settled one
// (delivered, or dropped for good) removes the item (a failed item's metadata joins its
// audio in failed/); a transient drop schedules a re-emission, unless the callback is
// past MaxSpoolAge (abandoned, metadata to failed/) or the dispatcher is shutting down
// (left in the spool for the next start).
func (u *Uploader) callbackDone(callID string, r callbacks.Result) {
	u.diskMu.Lock()
	defer u.diskMu.Unlock()
	u.mu.Lock()
	e := u.entries[callID]
	if e == nil || !e.awaiting {
		u.mu.Unlock()
		return
	}
	it, emits := e.item, e.emits
	u.mu.Unlock()
	now := u.o.Clock.Now()
	log := u.log.With("consumer", it.Consumer, "call_id", callID, "event_id", it.EventID)
	forget := func() {
		u.mu.Lock()
		delete(u.entries, callID)
		u.mu.Unlock()
	}
	switch {
	case r.Settled():
		if !r.Delivered {
			log.Warn("recording callback dropped by the consumer; not retried", "reason", r.Reason)
		}
		if it.State == StateFailed {
			if err := u.o.Spool.moveFailed(callID); err != nil {
				log.Error("recording callback: moving to failed/", "error", err)
			}
		} else if err := u.o.Spool.remove(callID); err != nil {
			log.Error("recording callback: removing metadata", "error", err)
		}
		forget()
	case r.Reason == callbacks.DropClosed || r.Reason == callbacks.DropShutdown:
		log.Info("recording callback not delivered before shutdown; kept for the next start")
		forget()
	case it.callbackAge(now) >= u.o.MaxSpoolAge:
		log.Error("recording callback abandoned after maximum spool age",
			"reason", r.Reason, "emissions", emits, "age", it.callbackAge(now))
		if err := u.o.Spool.moveFailed(callID); err != nil {
			log.Error("recording callback: moving to failed/", "error", err)
		}
		forget()
	default:
		delay := u.backoff(emits)
		log.Warn("recording callback not delivered; will re-emit", "reason", r.Reason, "retry_in", delay)
		u.mu.Lock()
		e.awaiting, e.due = false, now.Add(delay)
		u.mu.Unlock()
		u.signal()
	}
	u.reportSize()
}

// giveUp abandons an item: its audio goes to failed/, its metadata is marked failed with
// the reason, and the Observer is told. The caller emits the failed recording callback
// with the returned item; its metadata joins the audio in failed/ once that is settled.
func (u *Uploader) giveUp(it SpoolItem, reason callbacks.RecordingFailureReason, err error) SpoolItem {
	failed, merr := u.o.Spool.markFailed(it, reason, err)
	if merr != nil {
		u.log.Error("recording: marking the recording failed", "call_id", it.CallID, "error", merr)
	}
	if u.o.Observer != nil {
		u.o.Observer.GaveUp(failed, err)
	}
	return failed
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
