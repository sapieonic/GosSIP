package session

import (
	"fmt"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// endSynthetic registers a live call of consumer c and retires it at once, as the actor
// does when a call ends.
func endSynthetic(t *testing.T, m *Manager, c core.ConsumerID, id string) {
	t.Helper()
	e := &entry{id: id, consumer: c, view: CallView{ID: id, Consumer: c, State: core.StateEnded,
		Status: core.StatusBusy, EndedAt: m.clock.Now()}}
	if err := m.register(e); err != nil {
		t.Fatal(err)
	}
	m.retire(e)
}

func withMaxEnded(n int) func(*Config, *Deps) {
	return func(c *Config, _ *Deps) { c.MaxEndedPerConsumer = n }
}

// TestEndedCallBecomesCompactRecord: a call that ends leaves the live registry (its actor,
// channels and media go with it) and is served from its ended record.
func TestEndedCallBecomesCompactRecord(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	d.push(dialog.Failed{Code: 486})
	want := r.waitEnded(id)
	r.m.mu.RLock()
	_, live := r.m.calls[id]
	ec, ended := r.m.ended.byID[id]
	r.m.mu.RUnlock()
	if live || !ended {
		t.Fatalf("live %v, ended %v: want only the ended record", live, ended)
	}
	if ec.view.ID != id || ec.view.Status != want.Status || ec.view.SIPStatus != 486 {
		t.Fatalf("ended record %+v", ec.view)
	}
}

// TestEndedCapPerConsumerRealCalls: beyond the cap the consumer's oldest ended call is
// evicted early and GET reports it not found.
func TestEndedCapPerConsumerRealCalls(t *testing.T) {
	r := newRig(t, withMaxEnded(2))
	var ids []string
	for range 3 {
		id, d := r.connect(baseReq())
		d.push(dialog.Failed{Code: 486})
		r.waitEnded(id)
		ids = append(ids, id)
	}
	if _, ok := r.m.Get(agency, ids[0]); ok {
		t.Fatal("oldest ended call kept beyond the cap")
	}
	for _, id := range ids[1:] {
		if _, ok := r.m.Get(agency, id); !ok {
			t.Fatalf("ended call %s evicted too early", id)
		}
	}
}

// TestEndedCapIsolation: many ended calls of one consumer bound its memory by the cap and
// evict only its own oldest; another consumer's ended calls are untouched.
func TestEndedCapIsolation(t *testing.T) {
	const maxEnded, flood = 1000, 5000
	r := newRig(t, withMaxEnded(maxEnded))
	for i := range 10 {
		endSynthetic(t, r.m, voiceCore, fmt.Sprintf("call_vc_%d", i))
	}
	for i := range flood {
		endSynthetic(t, r.m, agency, fmt.Sprintf("call_ag_%d", i))
	}
	r.m.mu.RLock()
	all, own := r.m.ended.len(agency)
	_, vc := r.m.ended.len(voiceCore)
	ids := len(r.m.ended.byID)
	r.m.mu.RUnlock()
	if own != maxEnded || vc != 10 || all != maxEnded+10 || ids != all {
		t.Fatalf("kept agency %d, voice-core %d, all %d, index %d", own, vc, all, ids)
	}
	for i := range flood {
		_, ok := r.m.Get(agency, fmt.Sprintf("call_ag_%d", i))
		if want := i >= flood-maxEnded; ok != want {
			t.Fatalf("agency call %d found %v, want %v", i, ok, want)
		}
	}
	for i := range 10 {
		if _, ok := r.m.Get(voiceCore, fmt.Sprintf("call_vc_%d", i)); !ok {
			t.Fatalf("voice-core call %d evicted by agency's flood", i)
		}
	}
	if r.m.Active() != 0 {
		t.Fatalf("active %d", r.m.Active())
	}
}

// TestSweepCostProportionalToExpired: a sweep looks only at the calls it removes (plus the
// first one it keeps), never at the whole store.
func TestSweepCostProportionalToExpired(t *testing.T) {
	const n = 10000
	r := newRig(t, withMaxEnded(10*n))
	start := r.clock.Now()
	for i := range n {
		endSynthetic(t, r.m, agency, fmt.Sprintf("call_old_%d", i))
	}
	if got := r.m.sweep(start.Add(time.Hour)); got != 1 {
		t.Fatalf("sweep with nothing expired examined %d records, want 1", got)
	}
	r.clock.Advance(time.Hour) // runs the minute sweeps; nothing expires yet
	for i := range n {
		endSynthetic(t, r.m, agency, fmt.Sprintf("call_new_%d", i))
	}
	if got := r.m.sweep(start.Add(DefaultRetention)); got != n+1 {
		t.Fatalf("sweep expiring %d examined %d records, want %d", n, got, n+1)
	}
	r.m.mu.RLock()
	all, _ := r.m.ended.len(agency)
	r.m.mu.RUnlock()
	if all != n {
		t.Fatalf("%d kept, want %d", all, n)
	}
	if _, ok := r.m.Get(agency, "call_old_0"); ok {
		t.Fatal("expired call still found")
	}
	if _, ok := r.m.Get(agency, "call_new_0"); !ok {
		t.Fatal("unexpired call dropped")
	}
	if got := r.m.sweep(start.Add(DefaultRetention + time.Hour)); got != n {
		t.Fatalf("sweep expiring the rest examined %d, want %d", got, n)
	}
}

// TestGetHonoursRetentionBetweenSweeps: a call past Retention is not found even before the
// next sweep removes it.
func TestGetHonoursRetentionBetweenSweeps(t *testing.T) {
	r := newRig(t, func(c *Config, _ *Deps) { c.GCInterval = 48 * time.Hour })
	endSynthetic(t, r.m, agency, "call_x")
	r.clock.Advance(DefaultRetention)
	if _, ok := r.m.Get(agency, "call_x"); ok {
		t.Fatal("call found after Retention")
	}
}
