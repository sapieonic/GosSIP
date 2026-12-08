// Package adapters connects other GosSIP packages' metric hooks and observers
// to telemetry.Metrics. It lives outside telemetry so that telemetry stays a
// leaf package every other package can import; only the app wiring imports
// adapters.
package adapters

import (
	"errors"
	"net/netip"
	"strings"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/internal/ws"
)

// Callbacks returns a callbacks.Observer that records delivery outcomes.
func Callbacks(m *telemetry.Metrics) callbacks.Observer { return callbackObserver{m} }

type callbackObserver struct{ m *telemetry.Metrics }

func (o callbackObserver) Delivered(d callbacks.Delivery) {
	o.m.CallbackDelivered(string(d.Consumer), string(d.Event), d.Elapsed.Seconds())
}

func (o callbackObserver) Retried(d callbacks.Delivery, reason string) {
	o.m.CallbackRetried(string(d.Consumer), string(d.Event), reason)
}

func (o callbackObserver) Dropped(d callbacks.Delivery, reason callbacks.DropReason) {
	o.m.CallbackDropped(string(d.Consumer), string(d.Event), string(reason))
}

// WSHooks returns the media WebSocket hooks for one consumer's socket.
func WSHooks(m *telemetry.Metrics, consumer core.ConsumerID) ws.Hooks {
	c := string(consumer)
	return ws.Hooks{
		OnDropped: func(n int) { m.MediaWSDropped(c, telemetry.DirectionToConsumer, int64(n)) },
		OnInvalid: func(r ws.InvalidReason) { m.MediaWSInvalid(c, string(r)) },
	}
}

// MediaHooks returns the bridge hooks for one consumer's call.
func MediaHooks(m *telemetry.Metrics, consumer core.ConsumerID) media.Hooks {
	c := string(consumer)
	return media.Hooks{
		OnPlayoutDrop: func(n int) { m.MediaWSDropped(c, telemetry.DirectionToTrunk, int64(n)) },
		OnGapDrop:     func(n int) { m.MediaWSDropped(c, telemetry.DirectionToConsumer, int64(n)) },
	}
}

// SIPDrop returns a sip.DropFunc counting sip_unknown_source_drops_total. The
// source IP is not recorded.
func SIPDrop(m *telemetry.Metrics) sip.DropFunc {
	return func(_ netip.Addr, t sip.Transport, reason string) {
		m.UnknownSourceDrop(reason, strings.ToLower(string(t)))
	}
}

// TrunkStateChange returns a trunks.Config.OnStateChange that sets
// sip_trunk_up (1 for up, 0 for down or unknown).
func TrunkStateChange(m *telemetry.Metrics) func(core.TrunkKey, trunks.StateChange) {
	return func(k core.TrunkKey, ch trunks.StateChange) {
		m.TrunkUp(string(k.Consumer), k.ID, ch.To == trunks.StateUp)
	}
}

// TrunkDeleted returns a trunks.Config.OnDelete that removes the trunk's
// sip_trunk_up series. Chain it with other OnDelete work (limits.ForgetTrunk).
func TrunkDeleted(m *telemetry.Metrics) func(core.TrunkKey) {
	return func(k core.TrunkKey) { m.TrunkForget(string(k.Consumer), k.ID) }
}

// RegisterFailure counts a failed REGISTER for the trunk, labelled with the
// probe result class (timeout, rejected, error).
func RegisterFailure(m *telemetry.Metrics, k core.TrunkKey, result trunks.ProbeResult) {
	m.RegisterFailure(string(k.Consumer), k.ID, string(result))
}

// LimitRefusal records err in sip_limit_refusals_total when it is a
// limits.QuotaError or limits.CapacityError, and reports whether it was.
func LimitRefusal(m *telemetry.Metrics, consumer core.ConsumerID, err error) bool {
	var q *limits.QuotaError
	if errors.As(err, &q) {
		m.LimitRefusal(string(consumer), string(q.Limit))
		return true
	}
	var c *limits.CapacityError
	if errors.As(err, &c) {
		m.LimitRefusal(string(consumer), string(c.Limit))
		return true
	}
	return false
}
