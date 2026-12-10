// Package store is the portal's in-memory state: calls and their events, unverified
// deliveries, desired trunks and DIDs, DID offer policies, and an optional JSONL sink on disk
// (docs/test-portal-design.md §4.10). Every structure is bounded.
package store

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Bounds (§4.10).
const (
	MaxCalls          = 300      // calls kept; the oldest ended call goes first
	MaxLiveCalls      = 64       // the dial page refuses to dial beyond this
	MaxEventsPerCall  = 500      // the oldest non-final event goes first, counted
	MaxTotalRawBytes  = 64 << 20 // over all events; the oldest ended call goes whole
	MaxRawBytes       = 64 << 10 // per event; larger is truncated with a marker
	MaxUnverified     = 200      // ring
	MaxDesiredTrunks  = 50       // refuse more
	MaxDesiredDIDs    = 500      // refuse more
	MaxDIDPolicies    = 500      // refuse more (one per DID)
	noCallKey         = ""       // events without a call (sync) are kept under this key
	truncatedHeadSize = 32 << 10 // bytes of the original kept in a truncated event
)

// Errors returned when a bound is reached.
var (
	ErrTooManyTrunks = errors.New("store: too many desired trunks (at most 50)")
	ErrTooManyDIDs   = errors.New("store: too many desired DIDs (at most 500)")
	ErrEmptyID       = errors.New("store: empty id")
)

// Options configure a Memory. Zero values take the defaults of §4.10.
type Options struct {
	Clock   func() time.Time // time.Now when nil
	Log     *slog.Logger     // discarded when nil
	DataDir string           // "" disables the JSONL sink

	// Bounds, for tests; 0 means the default.
	MaxCalls         int
	MaxEventsPerCall int
	MaxTotalRawBytes int
	MaxUnverified    int
	SinkQueue        int   // default SinkQueueLen
	MaxFileBytes     int64 // default MaxSinkFileBytes
}

type callEntry struct {
	view     model.CallView
	events   []model.Event
	rawBytes int
}

// Memory implements model.Store. Safe for concurrent use; one RWMutex, no lock held across
// I/O (the sink has its own goroutine).
type Memory struct {
	clock func() time.Time
	log   *slog.Logger
	sink  *Sink

	maxCalls, maxEvents, maxTotal, maxUnverified int

	mu         sync.RWMutex
	seq        uint64
	calls      map[string]*callEntry
	order      []string // call ids, oldest first
	totalRaw   int
	unverified []model.Event // ring, oldest first
	trunks     map[string]model.DesiredTrunk
	dids       map[string]model.DesiredDID
	policies   map[string]model.DIDPolicy
}

var _ model.Store = (*Memory)(nil)

// NewMemory returns an empty store. With a DataDir it opens the JSONL sink (directory
// created 0700); Close flushes it.
func NewMemory(o Options) (*Memory, error) {
	m := &Memory{
		clock:         o.Clock,
		log:           o.Log,
		maxCalls:      or(o.MaxCalls, MaxCalls),
		maxEvents:     or(o.MaxEventsPerCall, MaxEventsPerCall),
		maxTotal:      or(o.MaxTotalRawBytes, MaxTotalRawBytes),
		maxUnverified: or(o.MaxUnverified, MaxUnverified),
		calls:         map[string]*callEntry{},
		trunks:        map[string]model.DesiredTrunk{},
		dids:          map[string]model.DesiredDID{},
		policies:      map[string]model.DIDPolicy{},
	}
	if m.clock == nil {
		m.clock = time.Now
	}
	if m.log == nil {
		m.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.DataDir != "" {
		s, err := OpenSink(SinkOptions{Dir: o.DataDir, Clock: m.clock, Log: m.log, Queue: o.SinkQueue, MaxFileBytes: o.MaxFileBytes})
		if err != nil {
			return nil, err
		}
		m.sink = s
	}
	return m, nil
}

func or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Close flushes and closes the sink, if any.
func (m *Memory) Close() error {
	if m.sink == nil {
		return nil
	}
	return m.sink.Close()
}

// Sink returns the JSONL sink, or nil without a DataDir.
func (m *Memory) Sink() *Sink { return m.sink }

// Record writes one record of kind (KindAudit, KindCheckRun) to the sink; without a sink it
// does nothing. It never blocks.
func (m *Memory) Record(kind string, data any) {
	if m.sink != nil {
		m.sink.Write(kind, data)
	}
}

// prepare redacts and bounds an event's raw body (defence in depth: callers already pass
// redacted data, §4.10).
func prepare(e model.Event) model.Event {
	e = e.Clone()
	if len(e.Raw) > 0 {
		e.Raw = model.Redact(e.Raw) // guard:M42
	}
	if len(e.Raw) > MaxRawBytes {
		e.Raw = truncateRaw(e.Raw)
	}
	return e
}

// truncateRaw replaces an oversized body with a JSON object that says so and keeps the start
// of the original as a string, so the event stays valid JSON and at most MaxRawBytes.
func truncateRaw(raw []byte) json.RawMessage {
	head := raw
	for n := truncatedHeadSize; ; n /= 2 {
		if len(head) > n {
			head = head[:n]
		}
		b, err := json.Marshal(struct {
			Truncated bool   `json:"truncated"`
			Bytes     int    `json:"bytes"`
			Head      string `json:"head"`
		}{true, len(raw), strings.ToValidUTF8(string(head), string(utf8.RuneError))})
		if err == nil && len(b) <= MaxRawBytes {
			return b
		}
	}
}

// isFinal reports whether an event ends a call (kept when older events are dropped).
func isFinal(e model.Event) bool {
	return e.Kind == model.EventCallback && (e.Name == "hangup" || e.Name == "inbound-status")
}

// AppendEvent stores e (redacted, bounded) under its call and returns it with Seq set. An
// event for an unknown call creates the call.
func (m *Memory) AppendEvent(e model.Event) model.Event {
	e = prepare(e)
	if e.At.IsZero() {
		e.At = m.clock()
	}
	m.mu.Lock()
	m.seq++
	e.Seq = m.seq
	c := m.entryLocked(e.CallID, e.At)
	c.events = append(c.events, e)
	c.rawBytes += len(e.Raw)
	m.totalRaw += len(e.Raw)
	if len(c.events) > m.maxEvents {
		m.dropOldestNonFinalLocked(c)
	}
	m.enforceTotalLocked(e.CallID)
	m.mu.Unlock()
	m.Record(KindEvent, e)
	return e.Clone()
}

// entryLocked returns the entry of id, creating (and making room for) it.
func (m *Memory) entryLocked(id string, at time.Time) *callEntry {
	c, ok := m.calls[id]
	if ok {
		return c
	}
	if id != noCallKey {
		m.makeRoomLocked()
	}
	c = &callEntry{view: model.CallView{ID: id, CreatedAt: at}}
	m.calls[id] = c
	m.order = append(m.order, id)
	return c
}

// makeRoomLocked evicts calls until one more fits: the oldest ended call first; live calls
// only when nothing else is left (the portal keeps at most MaxLiveCalls, so that means the
// edge offered far more inbound calls than the consumer's quota allows).
func (m *Memory) makeRoomLocked() {
	for m.callCountLocked() >= m.maxCalls {
		if !m.evictOldestLocked(true, "") && !m.evictOldestLocked(false, "") {
			return
		}
	}
}

func (m *Memory) callCountLocked() int {
	n := len(m.calls)
	if _, ok := m.calls[noCallKey]; ok {
		n--
	}
	return n
}

// evictOldestLocked removes the oldest call (ended only, if endedOnly), never keep or the
// no-call bucket. It reports whether one was removed.
func (m *Memory) evictOldestLocked(endedOnly bool, keep string) bool {
	for i, id := range m.order {
		if id == noCallKey || id == keep {
			continue
		}
		c := m.calls[id]
		if endedOnly && c.view.Live() {
			continue
		}
		m.totalRaw -= c.rawBytes
		delete(m.calls, id)
		m.order = slices.Delete(m.order, i, i+1)
		return true
	}
	return false
}

// dropOldestNonFinalLocked removes the oldest event of c that does not end the call.
func (m *Memory) dropOldestNonFinalLocked(c *callEntry) bool {
	for i, e := range c.events {
		if isFinal(e) {
			continue
		}
		c.rawBytes -= len(e.Raw)
		m.totalRaw -= len(e.Raw)
		c.events = slices.Delete(c.events, i, i+1)
		c.view.DroppedEvents++
		return true
	}
	return false
}

// enforceTotalLocked keeps the raw bytes of all events under the bound: whole ended calls
// go first, oldest first; then the oldest non-final events of the call holding the most.
func (m *Memory) enforceTotalLocked(current string) {
	for m.totalRaw > m.maxTotal {
		if m.evictOldestLocked(true, current) {
			continue
		}
		var big *callEntry
		for _, c := range m.calls {
			if big == nil || c.rawBytes > big.rawBytes {
				big = c
			}
		}
		if big == nil || !m.dropOldestNonFinalLocked(big) {
			return
		}
	}
}

// AppendUnverified keeps e in the ring of unverified deliveries (Trusted false) and returns it
// with Seq set. It never touches a call.
func (m *Memory) AppendUnverified(e model.Event) model.Event {
	e = prepare(e)
	e.Trusted = false
	if e.At.IsZero() {
		e.At = m.clock()
	}
	m.mu.Lock()
	m.seq++
	e.Seq = m.seq
	if len(m.unverified) >= m.maxUnverified {
		m.unverified = slices.Delete(m.unverified, 0, len(m.unverified)-m.maxUnverified+1)
	}
	m.unverified = append(m.unverified, e)
	m.mu.Unlock()
	m.Record(KindEvent, e)
	return e.Clone()
}

// UpdateCall applies f to the call, creating it (ID and CreatedAt set) when absent. f must
// not keep the pointer.
func (m *Memory) UpdateCall(id string, f func(*model.CallView)) {
	if id == noCallKey {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.entryLocked(id, m.clock())
	f(&c.view)
	c.view.ID = id
}

// Call returns a copy of the call and its events, oldest first.
func (m *Memory) Call(id string) (model.CallView, []model.Event, bool) {
	if id == noCallKey {
		return model.CallView{}, nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.calls[id]
	if !ok {
		return model.CallView{}, nil, false
	}
	evs := make([]model.Event, len(c.events))
	for i, e := range c.events {
		evs[i] = e.Clone()
	}
	return c.view.Clone(), evs, true
}

// Calls returns calls newest first (by CreatedAt, then insertion); limit ≤ 0 means all.
func (m *Memory) Calls(liveOnly bool, limit int) []model.CallView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]model.CallView, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		id := m.order[i]
		if id == noCallKey {
			continue
		}
		c := m.calls[id]
		if liveOnly && !c.view.Live() {
			continue
		}
		out = append(out, c.view.Clone())
	}
	slices.SortStableFunc(out, func(a, b model.CallView) int { return b.CreatedAt.Compare(a.CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Unverified returns the unverified deliveries for callID (all for ""), oldest first.
func (m *Memory) Unverified(callID string) []model.Event {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []model.Event
	for _, e := range m.unverified {
		if callID == "" || e.CallID == callID {
			out = append(out, e.Clone())
		}
	}
	return out
}

// Event returns one stored event of a call by its sequence number.
func (m *Memory) Event(callID string, seq uint64) (model.Event, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if c, ok := m.calls[callID]; ok {
		for _, e := range c.events {
			if e.Seq == seq {
				return e.Clone(), true
			}
		}
	}
	return model.Event{}, false
}

// Stats is a snapshot of the store's sizes, for tests and the status page.
type Stats struct {
	Calls, Live, Unverified int
	RawBytes                int
	SinkDropped             uint64
}

// Stats returns the current sizes.
func (m *Memory) Stats() Stats {
	m.mu.RLock()
	st := Stats{Calls: m.callCountLocked(), Unverified: len(m.unverified), RawBytes: m.totalRaw}
	for id, c := range m.calls {
		if id != noCallKey && c.view.Live() {
			st.Live++
		}
	}
	m.mu.RUnlock()
	if m.sink != nil {
		st.SinkDropped = m.sink.Dropped()
	}
	return st
}

// DesiredTrunks returns the desired trunks sorted by id.
func (m *Memory) DesiredTrunks() []model.DesiredTrunk {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]model.DesiredTrunk, 0, len(m.trunks))
	for _, t := range m.trunks {
		out = append(out, cloneTrunk(t))
	}
	slices.SortFunc(out, func(a, b model.DesiredTrunk) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// PutDesiredTrunk adds or replaces a desired trunk; it refuses a 51st.
func (m *Memory) PutDesiredTrunk(t model.DesiredTrunk) error {
	if t.ID == "" {
		return ErrEmptyID
	}
	t = cloneTrunk(t)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.trunks[t.ID]; !ok && len(m.trunks) >= MaxDesiredTrunks {
		return ErrTooManyTrunks
	}
	m.trunks[t.ID] = t
	return nil
}

// DeleteDesiredTrunk removes a desired trunk.
func (m *Memory) DeleteDesiredTrunk(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.trunks, id)
}

// DesiredDIDs returns the desired DIDs sorted by number.
func (m *Memory) DesiredDIDs() []model.DesiredDID {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]model.DesiredDID, 0, len(m.dids))
	for _, d := range m.dids {
		out = append(out, cloneDID(d))
	}
	slices.SortFunc(out, func(a, b model.DesiredDID) int { return cmp.Compare(a.Number, b.Number) })
	return out
}

// PutDesiredDID adds or replaces a desired DID; it refuses a 501st.
func (m *Memory) PutDesiredDID(d model.DesiredDID) error {
	if d.Number == "" {
		return ErrEmptyID
	}
	d = cloneDID(d)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.dids[d.Number]; !ok && len(m.dids) >= MaxDesiredDIDs {
		return ErrTooManyDIDs
	}
	m.dids[d.Number] = d
	return nil
}

// DeleteDesiredDID removes a desired DID; its offer policy is kept.
func (m *Memory) DeleteDesiredDID(number string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.dids, number)
}

// DIDPolicy returns the offer policy of a DID.
func (m *Memory) DIDPolicy(number string) (model.DIDPolicy, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.policies[number]
	return p, ok
}

// SetDIDPolicy sets the offer policy of a DID. Beyond MaxDIDPolicies numbers, a policy for
// a new number is ignored (and logged): the interface has no error to return.
func (m *Memory) SetDIDPolicy(number string, p model.DIDPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.policies[number]; !ok && len(m.policies) >= MaxDIDPolicies {
		m.log.Warn("store: too many DID policies; policy not kept")
		return
	}
	m.policies[number] = p
}

// cloneTrunk deep-copies a trunk body through JSON, so the store shares no pointers with
// callers. The password is kept (in memory only, §4.4).
func cloneTrunk(t model.DesiredTrunk) model.DesiredTrunk {
	t.Body = cloneJSON(t.Body)
	return t
}

func cloneDID(d model.DesiredDID) model.DesiredDID {
	d.Body = cloneJSON(d.Body)
	return d
}

func cloneJSON[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
}
