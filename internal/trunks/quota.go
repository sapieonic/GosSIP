package trunks

import (
	"fmt"

	"github.com/sapieonic/gossip/internal/core"
)

// Quota bounds what one consumer may store, so one consumer cannot grow the
// edge's probe loops, metric series and SIP allowlist without bound. A zero
// field means no limit.
type Quota struct {
	// MaxTrunks bounds the consumer's trunks; only creating a trunk is
	// refused, replacing one never is.
	MaxTrunks int
	// MaxSourceCIDRs bounds the inbound_source_cidrs entries over all of
	// the consumer's trunks.
	MaxSourceCIDRs int
}

// ProblemLimitReached: a per-consumer quota is reached (invalid_request,
// details.problem; the API declares neither 409 nor 429 for the PUT).
const ProblemLimitReached = "limit_reached"

// checkQuotaLocked refuses storing s as trunk key when that would exceed the
// consumer's quota. exists is true when key is being replaced. Called with
// r.mu held, so concurrent PUTs cannot both pass the check.
func (r *Registry) checkQuotaLocked(key core.TrunkKey, s Settings, exists bool) error {
	if r.cfg.Quota == nil {
		return nil
	}
	q := r.cfg.Quota(key.Consumer)
	others, cidrs, oldCIDRs := 0, len(s.InboundSourceCIDRs), 0
	for k, rec := range r.trunks {
		switch {
		case k == key:
			oldCIDRs = len(rec.settings.InboundSourceCIDRs)
		case k.Consumer == key.Consumer:
			others++
			cidrs += len(rec.settings.InboundSourceCIDRs)
		}
	}
	if !exists && q.MaxTrunks > 0 && others >= q.MaxTrunks {
		return &ValidationError{Fields: []*FieldError{{
			Field: "trunk_id", Problem: ProblemLimitReached,
			Message: fmt.Sprintf("trunk_id cannot be created: the consumer already has the maximum of %d trunks", q.MaxTrunks),
		}}}
	}
	// A replacement that does not add sources passes even over the limit
	// (the limit may have been lowered since).
	if q.MaxSourceCIDRs > 0 && cidrs > q.MaxSourceCIDRs && (!exists || len(s.InboundSourceCIDRs) > oldCIDRs) {
		return &ValidationError{Fields: []*FieldError{{
			Field: "inbound_source_cidrs", Problem: ProblemLimitReached,
			Message: fmt.Sprintf("inbound_source_cidrs would bring the consumer's total to %d entries, over the maximum of %d", cidrs, q.MaxSourceCIDRs),
		}}}
	}
	return nil
}
