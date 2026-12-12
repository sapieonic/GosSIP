// Package journal is the crash-recovery journal of live calls (ADR 0030).
//
// When a call's dialog exists at the trunk (outbound: our ACK of the 2xx; inbound: our 200,
// before the caller's ACK) the call actor hands an Entry to the Journal: what is needed to send an in-dialog
// BYE from another process (dialog.Record) and to emit the consumer's final callback
// (consumer, direction, numbers, trunk, client_ref, timings, callback URLs and the next
// callback sequence). The Journal writes it as <spool>/journal/<call_id>.json, mode 0600,
// atomically (temp file, fsync, rename, directory fsync). When the call ends normally the
// actor deletes it. After a crash the next start Loads what is left, ends each leg with
// BYE and emits the final callback (session.Manager.RecoverDialogs), then Removes it.
//
// Save never blocks on the disk: it queues the write for one of a few writer goroutines
// (a call always goes to the same one, so its operations stay in order), which keeps
// fsync off the call actor and off the media path. Delete queues the removal the same way
// but returns only once it is durable (unlink, directory fsync), bounded by
// Options.DeleteWait: the actor deletes the entry before it emits the call's final
// callback, so a crash after that callback cannot end the call a second time at the next
// start. A Delete that overtakes a queued Save cancels it: a call shorter than the queue
// never touches the disk. A crash between the 200 OK and the write leaves the leg unjournaled (orphaned
// at the carrier); the window is the queue delay plus one fsync.
package journal

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// SubDir is the spool subdirectory that holds the journal.
const SubDir = "journal"

const (
	entryVersion   = 1
	suffix         = ".json"
	tmpSuffix      = ".tmp"
	corruptSuffix  = ".corrupt"
	defaultWorkers = 4
	// DefaultDeleteWait bounds how long Delete waits for the removal to be durable.
	DefaultDeleteWait = 2 * time.Second
)

// Entry is one live dialog in the journal.
type Entry struct {
	Version int `json:"version"`
	// CallID is the edge call id (call_<ULID>); it names the file.
	CallID    string          `json:"call_id"`
	Consumer  core.ConsumerID `json:"consumer"`
	Direction core.Direction  `json:"direction"`
	TrunkID   string          `json:"trunk_id"`
	// DID is the called DID of an inbound call.
	DID       string  `json:"did,omitempty"`
	To        string  `json:"to"`
	From      string  `json:"from"`
	SIPCallID string  `json:"sip_call_id"`
	Codec     string  `json:"codec,omitempty"`
	ClientRef *string `json:"client_ref,omitempty"`
	// CallbackURLs are the call's per-call overrides.
	CallbackURLs callbacks.CallbackURLs `json:"callback_urls"`
	// NextSequence is the callback sequence the final callback carries (at least).
	NextSequence int64 `json:"next_sequence"`
	// Offer is the inbound offer summary of inbound-status (inbound calls).
	Offer      *callbacks.OfferSummary `json:"offer,omitempty"`
	CreatedAt  time.Time               `json:"created_at"`
	RingingAt  time.Time               `json:"ringing_at,omitzero"`
	AnsweredAt time.Time               `json:"answered_at"`
	// SavedAt is when the entry was handed to the Journal.
	SavedAt time.Time `json:"saved_at"`
	// Dialog is what ByeFromRecord needs.
	Dialog dialog.Record `json:"dialog"`
	// TraceParent is the W3C traceparent of the call's span, so call.recover continues
	// the crashed call's trace (telemetry.FormatTraceParent); empty: a root.
	TraceParent string `json:"traceparent,omitempty"`
}

// callIDPattern is common.json#/$defs/CallId: file names are built from call ids only.
var callIDPattern = regexp.MustCompile(`^call_[0-9A-HJKMNP-TV-Z]{26}$`)

// ErrInvalidEntry: the entry is incomplete or names no valid call.
var ErrInvalidEntry = errors.New("journal: invalid entry")

// Validate reports whether e can be recovered.
func (e Entry) Validate() error {
	switch {
	case e.Version != entryVersion:
		return fmt.Errorf("%w: version %d", ErrInvalidEntry, e.Version)
	case !callIDPattern.MatchString(e.CallID):
		return fmt.Errorf("%w: call id %q", ErrInvalidEntry, e.CallID)
	case !e.Consumer.Valid():
		return fmt.Errorf("%w: consumer %q", ErrInvalidEntry, e.Consumer)
	case !e.Direction.Valid():
		return fmt.Errorf("%w: direction %q", ErrInvalidEntry, e.Direction)
	case e.AnsweredAt.IsZero() || e.CreatedAt.IsZero():
		return fmt.Errorf("%w: timings", ErrInvalidEntry)
	case !e.Dialog.Valid():
		return fmt.Errorf("%w: dialog record", ErrInvalidEntry)
	}
	return nil
}

// Options configure a Journal.
type Options struct {
	// SpoolDir is the recording spool; the journal lives in SpoolDir/journal. Required.
	SpoolDir string
	// Workers is the number of writer goroutines (default 4).
	Workers int
	// DeleteWait bounds how long Delete waits for its removal to reach the disk
	// (default DefaultDeleteWait); after it Delete returns, logs, and the removal
	// stays queued.
	DeleteWait time.Duration
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// Stats count the Journal's work since Open.
type Stats struct {
	Writes, Deletes, Errors uint64
	// DeleteTimeouts counts Deletes that returned before their removal was durable
	// (Options.DeleteWait).
	DeleteTimeouts uint64
	// Coalesced counts Saves cancelled by their call's Delete before they were written.
	Coalesced uint64
	// WriteTime is the total time spent writing entries (marshal, write, fsync, rename,
	// directory fsync); MaxWrite the longest single write.
	WriteTime, MaxWrite time.Duration
}

// Journal is the dialog journal. It is safe for concurrent use.
type Journal struct {
	dir        string
	log        *slog.Logger
	deleteWait time.Duration
	shards     []*shard
	wg         sync.WaitGroup

	statsMu sync.Mutex
	stats   Stats
}

type op struct {
	entry *Entry // nil: delete
	// done are closed once the operation is applied (Delete waits on them); an op
	// replaced in the queue hands its waiters to the one that replaces it.
	done []chan struct{}
}

func (o op) finished() {
	for _, c := range o.done {
		close(c)
	}
}

type shard struct {
	mu      sync.Mutex
	pending map[string]op
	order   []string
	closed  bool
	wake    chan struct{}
}

// Open creates the journal directory if needed (mode 0700) and starts the writers.
func Open(o Options) (*Journal, error) {
	if o.SpoolDir == "" {
		return nil, errors.New("journal: Options.SpoolDir is required")
	}
	dir := filepath.Join(o.SpoolDir, SubDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("journal: creating %s: %w", dir, err)
	}
	if o.Workers <= 0 {
		o.Workers = defaultWorkers
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.DeleteWait <= 0 {
		o.DeleteWait = DefaultDeleteWait
	}
	j := &Journal{dir: dir, log: o.Logger.With("component", "dialog_journal"), deleteWait: o.DeleteWait}
	for range o.Workers {
		s := &shard{pending: map[string]op{}, wake: make(chan struct{}, 1)}
		j.shards = append(j.shards, s)
		j.wg.Add(1)
		go j.run(s)
	}
	return j, nil
}

// Dir returns the journal directory.
func (j *Journal) Dir() string { return j.dir }

func (j *Journal) path(callID string) string { return filepath.Join(j.dir, callID+suffix) }

func (j *Journal) shardOf(callID string) *shard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(callID))
	return j.shards[h.Sum32()%uint32(len(j.shards))]
}

// Save queues e to be written. It never blocks on the disk. An invalid entry is logged
// and dropped; so is a Save after Close.
func (j *Journal) Save(e Entry) {
	e.Version = entryVersion
	if err := e.Validate(); err != nil {
		j.fail("not journaling the dialog", e.CallID, err)
		return
	}
	j.enqueue(e.CallID, op{entry: &e})
}

// Delete removes callID's entry (a Save of it still queued is cancelled) and returns once
// the removal is durable: the file unlinked and the directory fsynced, behind whatever
// its writer was doing. It waits at most Options.DeleteWait; past that it logs, counts
// Stats.DeleteTimeouts and returns with the removal still queued. After Close it removes
// the file at once.
func (j *Journal) Delete(callID string) {
	if !callIDPattern.MatchString(callID) {
		return
	}
	done := make(chan struct{})
	if !j.enqueue(callID, op{done: []chan struct{}{done}}) {
		j.apply(callID, op{})
		return
	}
	t := time.NewTimer(j.deleteWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		j.count(func(st *Stats) { st.DeleteTimeouts++ })
		j.log.Warn("journal entry removal not on disk yet; a crash now would recover the call again",
			"call_id", callID, "waited", j.deleteWait)
	}
}

func (j *Journal) enqueue(callID string, o op) bool {
	s := j.shardOf(callID)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if o.entry != nil {
			j.fail("journal closed: dialog not journaled", callID, nil)
		}
		return false
	}
	prev, queued := s.pending[callID]
	if !queued {
		s.order = append(s.order, callID)
	}
	o.done = append(o.done, prev.done...)
	s.pending[callID] = o
	s.mu.Unlock()
	if queued && prev.entry != nil && o.entry == nil {
		j.count(func(st *Stats) { st.Coalesced++ })
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return true
}

// Close writes what is queued, then stops the writers. Deletes after Close are done at
// once; Saves are dropped.
func (j *Journal) Close() {
	for _, s := range j.shards {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	j.wg.Wait()
}

func (j *Journal) run(s *shard) {
	defer j.wg.Done()
	for {
		s.mu.Lock()
		if len(s.order) == 0 {
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			<-s.wake
			continue
		}
		id := s.order[0]
		s.order[0] = ""
		s.order = s.order[1:]
		o := s.pending[id]
		delete(s.pending, id)
		s.mu.Unlock()
		j.apply(id, o)
		o.finished()
	}
}

func (j *Journal) apply(callID string, o op) {
	if o.entry == nil {
		err := os.Remove(j.path(callID))
		if err == nil {
			err = syncDir(j.dir) // the unlink itself must survive a crash
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			j.fail("removing journal entry", callID, err)
			return
		}
		j.count(func(st *Stats) { st.Deletes++ })
		return
	}
	start := time.Now()
	if err := j.write(*o.entry); err != nil {
		j.fail("writing journal entry", callID, err)
		return
	}
	d := time.Since(start)
	j.count(func(st *Stats) {
		st.Writes++
		st.WriteTime += d
		st.MaxWrite = max(st.MaxWrite, d)
	})
}

func (j *Journal) write(e Entry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, "."+e.CallID+".*"+tmpSuffix) // mode 0600
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, j.path(e.CallID)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(j.dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the journal directory
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func (j *Journal) fail(msg, callID string, err error) {
	j.count(func(st *Stats) { st.Errors++ })
	j.log.Error(msg, "call_id", callID, "error", err)
}

func (j *Journal) count(f func(*Stats)) {
	j.statsMu.Lock()
	f(&j.stats)
	j.statsMu.Unlock()
}

// Stats returns the counters.
func (j *Journal) Stats() Stats {
	j.statsMu.Lock()
	defer j.statsMu.Unlock()
	return j.stats
}

// Load reads every entry a previous process left, oldest first (by SavedAt). Half-written
// temp files are removed. A file that cannot be read or is not a valid entry is renamed
// to <name>.corrupt (kept for inspection, never loaded again) and logged; it does not
// stop the others. Call it before any Save.
func (j *Journal) Load() ([]Entry, error) {
	des, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, fmt.Errorf("journal: reading %s: %w", j.dir, err)
	}
	var out []Entry
	for _, de := range des {
		name := de.Name()
		p := filepath.Join(j.dir, name)
		switch {
		case !de.Type().IsRegular():
			continue
		case strings.HasSuffix(name, tmpSuffix):
			j.log.Warn("removing half-written journal entry", "file", name)
			_ = os.Remove(p)
			continue
		case !strings.HasSuffix(name, suffix):
			continue
		}
		e, err := readEntry(p, strings.TrimSuffix(name, suffix))
		if err != nil {
			j.log.Error("unreadable journal entry; renamed to .corrupt, its call is not recovered", "file", name, "error", err)
			_ = os.Rename(p, p+corruptSuffix)
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].SavedAt.Equal(out[b].SavedAt) {
			return out[a].SavedAt.Before(out[b].SavedAt)
		}
		return out[a].CallID < out[b].CallID
	})
	return out, nil
}

func readEntry(path, callID string) (Entry, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the journal directory
	if err != nil {
		return Entry{}, err
	}
	var e Entry
	if err := json.Unmarshal(b, &e); err != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrInvalidEntry, err)
	}
	if err := e.Validate(); err != nil {
		return Entry{}, err
	}
	if e.CallID != callID {
		return Entry{}, fmt.Errorf("%w: call_id %q in %s", ErrInvalidEntry, e.CallID, callID+suffix)
	}
	return e, nil
}

// Remove deletes callID's entry at once (after recovery). A missing entry is not an
// error.
func (j *Journal) Remove(callID string) error {
	if !callIDPattern.MatchString(callID) {
		return fmt.Errorf("%w: call id %q", ErrInvalidEntry, callID)
	}
	if err := os.Remove(j.path(callID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
