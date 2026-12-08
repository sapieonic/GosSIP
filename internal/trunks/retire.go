package trunks

import (
	"net/netip"

	"github.com/sapieonic/gossip/internal/core"
)

// DefaultMaxRetiredSources is the default of Config.MaxRetiredSources.
const DefaultMaxRetiredSources = 1024

// retiredSources are the inbound sources of a trunk key's deleted or
// replaced generations that still had live calls. Live calls are counted per
// trunk key (ChannelCounter), so they stay until no call of any generation
// of that key is left. There is one entry per key: re-PUTs merge into it.
type retiredSources struct {
	sources []retiredPrefix // oldest first
}

// retiredPrefix is one retired source and the order in which it retired.
type retiredPrefix struct {
	p   netip.Prefix // masked
	seq uint64
}

// retireLocked keeps old's sources in the allowlist while its trunk key has
// live calls, and starts the sweep that drops them once the calls end. cur
// is the generation replacing old (nil on delete): sources it still has are
// not retired, being in the allowlist anyway. The key's entry is merged, not
// appended, and the consumer's retired sources are capped
// (Config.MaxRetiredSources), so re-PUTs cannot grow the allowlist without
// bound. Called with r.mu held for writing, before rebuildSourcesLocked.
func (r *Registry) retireLocked(old, cur *record) {
	key := old.key
	if r.active(key) == 0 {
		delete(r.retired, key) // no call of any generation is left
		return
	}
	keep := make(map[netip.Prefix]bool)
	if cur != nil {
		for _, p := range cur.sourcesOf() {
			keep[p.Masked()] = true
		}
	}
	rs := r.retired[key]
	if rs == nil {
		rs = &retiredSources{}
		r.retired[key] = rs
	}
	retiring := make(map[netip.Prefix]bool)
	for _, p := range old.sourcesOf() {
		if p = p.Masked(); !keep[p] {
			retiring[p] = true
		}
	}
	// Drop what the new generation has again and what retires afresh (it
	// moves to the end, as the newest).
	kept := rs.sources[:0]
	for _, e := range rs.sources {
		if !keep[e.p] && !retiring[e.p] {
			kept = append(kept, e)
		}
	}
	clear(rs.sources[len(kept):])
	rs.sources = kept
	for _, p := range old.sourcesOf() {
		if p = p.Masked(); retiring[p] {
			delete(retiring, p) // once, even if listed twice
			r.retireSeq++
			rs.sources = append(rs.sources, retiredPrefix{p: p, seq: r.retireSeq})
		}
	}
	if len(rs.sources) == 0 {
		delete(r.retired, key)
	}
	r.capRetiredLocked(key.Consumer)
	if len(r.retired) == 0 || r.sweeping || r.closed {
		return
	}
	r.sweeping = true
	r.wg.Add(1)
	go r.sweepRetired()
}

// capRetiredLocked drops consumer c's oldest retired sources while it has
// more than Config.MaxRetiredSources. A dropped source may still carry a
// live call's in-dialog requests; that is logged. Called with r.mu held for
// writing.
func (r *Registry) capRetiredLocked(c core.ConsumerID) {
	total := 0
	for k, rs := range r.retired {
		if k.Consumer == c {
			total += len(rs.sources)
		}
	}
	dropped := 0
	for ; total > r.cfg.MaxRetiredSources; total-- {
		var oldest core.TrunkKey
		var seq uint64
		for k, rs := range r.retired {
			if k.Consumer == c && (seq == 0 || rs.sources[0].seq < seq) {
				oldest, seq = k, rs.sources[0].seq
			}
		}
		rs := r.retired[oldest]
		rs.sources[0] = retiredPrefix{}
		rs.sources = rs.sources[1:]
		if len(rs.sources) == 0 {
			delete(r.retired, oldest)
		}
		dropped++
	}
	if dropped > 0 {
		r.log.Warn("retired inbound sources over the limit: oldest dropped while calls may still use them",
			"consumer", c, "dropped", dropped, "limit", r.cfg.MaxRetiredSources)
	}
}

// retiredCount returns the number of retired sources of consumer c.
func (r *Registry) retiredCount(c core.ConsumerID) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for k, rs := range r.retired {
		if k.Consumer == c {
			n += len(rs.sources)
		}
	}
	return n
}

// pruneRetiredLocked drops retired sources whose trunk key has no live call
// left and pushes the smaller allowlist. It reports whether any remain.
// Called with r.mu held for writing.
func (r *Registry) pruneRetiredLocked() bool {
	n := len(r.retired)
	for k := range r.retired {
		if r.active(k) == 0 {
			delete(r.retired, k)
		}
	}
	if len(r.retired) != n {
		r.rebuildSourcesLocked()
	}
	return len(r.retired) > 0
}

// sweepRetired re-checks the retired sources every RetireRecheck until none
// is left or the registry closes.
func (r *Registry) sweepRetired() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			r.mu.Lock()
			r.sweeping = false
			r.mu.Unlock()
			return
		case <-r.cfg.Clock.After(r.cfg.RetireRecheck):
		}
		r.mu.Lock()
		if !r.pruneRetiredLocked() {
			r.sweeping = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}
