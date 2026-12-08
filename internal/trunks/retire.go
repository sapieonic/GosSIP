package trunks

import (
	"net/netip"

	"github.com/sapieonic/gossip/internal/core"
)

// retiredSources are the inbound sources of a deleted or replaced trunk
// generation that still had live calls. Live calls are counted per trunk key
// (ChannelCounter), so they stay until no call of any generation of that key
// is left.
type retiredSources struct {
	key     core.TrunkKey
	sources []netip.Prefix
}

// retireLocked keeps rec's sources in the allowlist while its trunk key has
// live calls, and starts the sweep that drops them once the calls end.
// Called with r.mu held for writing, before rebuildSourcesLocked.
func (r *Registry) retireLocked(rec *record) {
	if r.active(rec.key) == 0 {
		return
	}
	r.retired = append(r.retired, retiredSources{key: rec.key, sources: rec.sourcesOf()})
	if r.sweeping || r.closed {
		return
	}
	r.sweeping = true
	r.wg.Add(1)
	go r.sweepRetired()
}

// pruneRetiredLocked drops retired sources whose trunk key has no live call
// left and pushes the smaller allowlist. It reports whether any remain.
// Called with r.mu held for writing.
func (r *Registry) pruneRetiredLocked() bool {
	n := len(r.retired)
	kept := r.retired[:0]
	for _, rs := range r.retired {
		if r.active(rs.key) > 0 {
			kept = append(kept, rs)
		}
	}
	clear(r.retired[len(kept):])
	r.retired = kept
	if len(kept) != n {
		r.rebuildSourcesLocked()
	}
	return len(kept) > 0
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
