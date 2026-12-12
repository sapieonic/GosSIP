// Package inbound routes new inbound INVITEs (brief §3 phase 3, ADR 0009, PA-12).
//
// Router.Handle is installed with dialog.Layer.SetInbound. The source address was already
// allowed by the SIP read filter, and the layer has sent 100 Trying. The router then:
//
//  1. while draining answers 503 with Retry-After;
//  2. finds the candidate trunks of the source address (trunks.Registry.BySource); none
//     gives 403;
//  3. reads the called number from the To user, then the Request-URI user, with each
//     candidate trunk's number format (sip.ParseNumber) and looks it up in the DID table;
//  4. a DID whose trunk is one of the candidates is a match; a DID on another trunk gives
//     403; no DID gives 404;
//  5. matches for more than one consumer (a source shared by several consumers' trunks,
//     the number read differently by their formats) give 403 ambiguous_number: candidate
//     order must not decide which consumer gets a call (ADR 0029).
//
// Refusals send no callback and create no call; they are counted in
// sip_invites_total{direction="inbound",result}. A match is handed to the call manager
// (session.Manager.AcceptInbound), which takes the lease, posts the offer and runs the
// call.
package inbound

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	siplib "github.com/emiago/sipgo/sip"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/session"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
)

// Results counted in sip_invites_total{direction="inbound"} for refused INVITEs.
const (
	ResultDraining   = "draining"
	ResultNoTrunk    = "no_trunk"       // 403: the source matched no trunk
	ResultUnknownDID = "unknown_number" // 404: no DID for the called number
	ResultWrongTrunk = "wrong_trunk"    // 403: the DID is on a trunk the source does not match
	// ResultAmbiguousDID (403): the called number matches DIDs of two consumers whose
	// trunks share the source (each read with its own trunk's number format).
	ResultAmbiguousDID = "ambiguous_number"
)

// TrunkIndex is what the router needs of the trunk registry (*trunks.Registry).
type TrunkIndex interface {
	BySource(ip netip.Addr) []core.TrunkKey
	Target(key core.TrunkKey) (trunks.Target, bool)
}

// DIDLookup is the inbound view of the DID table (*dids.Table).
type DIDLookup interface {
	Lookup(number string) (dids.DID, bool)
}

// Calls is the call manager (*session.Manager).
type Calls interface {
	Draining() bool
	AcceptInbound(d session.InboundDialog, r session.InboundRoute)
}

// Config configures a Router. Trunks, DIDs and Calls are required.
type Config struct {
	Trunks TrunkIndex
	DIDs   DIDLookup
	Calls  Calls
	// DrainRetryAfter is the Retry-After of the 503 while draining (default 60 s).
	DrainRetryAfter time.Duration
	Metrics         *telemetry.Metrics
	Logger          *slog.Logger
	// TracerProvider makes the sip.invite span of a refused INVITE (ADR 0034); nil means
	// no tracing.
	TracerProvider trace.TracerProvider
}

// Router routes inbound INVITEs to the owning consumer's call.
type Router struct {
	cfg    Config
	log    *slog.Logger
	tracer trace.Tracer
	spans  spanBucket // refusal root spans (ADR 0034)
}

// Refusal spans are root spans a sender chooses to cause: a scanner's flood of INVITEs
// would otherwise fill the span queue and push out call spans. At most refusalSpanRate a
// second are made, with bursts of refusalSpanBurst; the rest are counted in
// sip_invites_total only (ADR 0034 item 3).
const (
	refusalSpanRate  = 5
	refusalSpanBurst = 20
)

// spanBucket is a token bucket for refusal spans.
type spanBucket struct {
	mu     sync.Mutex
	now    func() time.Time
	tokens float64
	last   time.Time
}

// take reports whether a span may be made now, and takes a token if so.
func (b *spanBucket) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.last.IsZero() {
		b.tokens = refusalSpanBurst
	} else if dt := now.Sub(b.last); dt > 0 {
		b.tokens = min(refusalSpanBurst, b.tokens+dt.Seconds()*refusalSpanRate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// New returns a Router.
func New(cfg Config) (*Router, error) {
	if cfg.Trunks == nil || cfg.DIDs == nil || cfg.Calls == nil {
		return nil, errors.New("inbound: Config.Trunks, DIDs and Calls are required")
	}
	if cfg.DrainRetryAfter <= 0 {
		cfg.DrainRetryAfter = 60 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Router{
		cfg: cfg, log: cfg.Logger.With("component", "inbound"), tracer: telemetry.Tracer(cfg.TracerProvider),
		spans: spanBucket{now: time.Now},
	}, nil
}

// Handle is the dialog layer's inbound handler: layer.SetInbound(router.Handle).
func (r *Router) Handle(d *dialog.InboundDialog) { r.Route(d) }

// Route routes one INVITE (Handle without the concrete dialog type, for tests).
func (r *Router) Route(d session.InboundDialog) {
	info := d.Info()
	log := r.log.With("sip_call_id", info.CallID, "source", info.Source.String())
	if r.cfg.Calls.Draining() {
		r.refuse(d, constNumber(info.ToUser), telemetry.ConsumerNone, ResultDraining, 503,
			siplib.NewHeader("Retry-After", strconv.Itoa(max(int(r.cfg.DrainRetryAfter/time.Second), 1))))
		return
	}
	cands := r.cfg.Trunks.BySource(info.Source.Addr())
	if len(cands) == 0 {
		log.Info("inbound INVITE from a source that matches no trunk")
		r.refuse(d, constNumber(info.ToUser), telemetry.ConsumerNone, ResultNoTrunk, 403)
		return
	}
	route, owner, rival, found := r.match(info, cands)
	switch {
	case found && rival != "":
		log.Warn("inbound INVITE matches DIDs of two consumers on a shared source; refused",
			"to", info.ToUser, "request_user", info.RequestUser,
			"consumer", string(owner), "did", route.DID.Number, "other_consumer", string(rival))
		r.refuse(d, constNumber(route.DID.Number), telemetry.ConsumerNone, ResultAmbiguousDID, 403)
		return
	case found:
	case owner != "":
		log.Info("inbound INVITE for a DID on another trunk", "consumer", string(owner))
		r.refuse(d, r.calledNumber(info, cands), string(owner), ResultWrongTrunk, 403)
		return
	default:
		log.Info("inbound INVITE for an unknown number", "to", info.ToUser, "request_user", info.RequestUser)
		r.refuse(d, r.calledNumber(info, cands), telemetry.ConsumerNone, ResultUnknownDID, 404)
		return
	}
	caller := "anonymous"
	if info.HasCaller {
		caller = session.PartyNumber(info.Caller.User, route.Trunk)
	}
	route.From = caller
	route.To = route.DID.Number
	log.Info("inbound call routed", "consumer", string(route.DID.Consumer), "did", route.DID.Number, "trunk_id", route.DID.TrunkID)
	r.cfg.Calls.AcceptInbound(d, route)
}

// match finds the DID of the called number among the candidate trunks. owner is set when
// a DID exists but on a trunk the source does not match. rival is set when the To and
// Request-URI users, read with every candidate trunk's number format, match DIDs of more
// than one consumer: the call is then refused rather than given to the first by candidate
// order (ADR 0029). Otherwise the first match wins (To before Request-URI, candidates in
// BySource order).
func (r *Router) match(info dialog.IncomingCall, cands []core.TrunkKey) (route session.InboundRoute, owner, rival core.ConsumerID, found bool) {
	users := []string{info.ToUser}
	if info.RequestUser != info.ToUser {
		users = append(users, info.RequestUser)
	}
	for _, user := range users {
		if user == "" {
			continue
		}
		for _, key := range cands {
			tgt, ok := r.cfg.Trunks.Target(key)
			if !ok {
				continue
			}
			num, ok := sip.ParseNumber(user, tgt.NumberFormat, tgt.CountryCode)
			if !ok {
				continue
			}
			did, ok := r.cfg.DIDs.Lookup(num)
			if !ok {
				continue
			}
			if !slices.Contains(cands, did.Trunk()) {
				owner = did.Consumer
				continue
			}
			trunk, ok := r.cfg.Trunks.Target(did.Trunk())
			if !ok {
				continue
			}
			switch {
			case !found:
				route, found = session.InboundRoute{DID: did, Trunk: trunk}, true
			case did.Consumer != route.DID.Consumer:
				return route, route.DID.Consumer, did.Consumer, true
			}
		}
	}
	if found {
		owner = route.DID.Consumer
	}
	return route, owner, "", found
}

// calledNumber returns the To user read with the first candidate trunk's number format
// (E.164 when it can be), for the masked number of a refusal span. It is evaluated only
// when that span records.
func (r *Router) calledNumber(info dialog.IncomingCall, cands []core.TrunkKey) func() string {
	return func() string {
		for _, key := range cands {
			if tgt, ok := r.cfg.Trunks.Target(key); ok {
				if n, ok := sip.ParseNumber(info.ToUser, tgt.NumberFormat, tgt.CountryCode); ok {
					return n
				}
			}
		}
		return info.ToUser
	}
}

// constNumber is a called number already known.
func constNumber(n string) func() string { return func() string { return n } }

// refuse answers a refused INVITE; called gives the called number (masked on the span).
func (r *Router) refuse(d session.InboundDialog, called func() string, consumer, result string, code int, extra ...siplib.Header) {
	// The INVITE matched no DID on a trunk: the trunk label is none.
	r.cfg.Metrics.Invite(consumer, telemetry.DirectionInbound, telemetry.TrunkNone, result)
	r.refusalSpan(called, consumer, result, code)
	if err := d.Reject(code, sip.Reason{}, extra...); err != nil {
		r.log.Debug("reject not sent", "error", err)
		return
	}
	r.cfg.Metrics.FinalResponse(consumer, telemetry.DirectionInbound, telemetry.TrunkNone, code)
}

// refusalSpan records a refused INVITE as a short root sip.invite SERVER span (ADR 0034):
// no call exists, so this is all the trace there is. The called number is masked (ADR 0036)
// and worked out only for a span that records. Refusal spans are rate-limited (spanBucket).
func (r *Router) refusalSpan(called func() string, consumer, result string, code int) {
	if !r.spans.take() {
		return
	}
	_, s := r.tracer.Start(context.Background(), "sip.invite", trace.WithSpanKind(trace.SpanKindServer), trace.WithNewRoot())
	if s.IsRecording() {
		s.SetAttributes(
			attribute.String("consumer", consumer),
			attribute.String("trunk_id", telemetry.TrunkNone),
			attribute.String("result", result),
			attribute.Int("sip_status", code),
			attribute.String("did_masked", telemetry.MaskE164(called())), // guard:M32 — only masked
		)
	}
	s.End()
}

var (
	_ session.InboundDialog = (*dialog.InboundDialog)(nil)
	_ Calls                 = (*session.Manager)(nil)
	_ TrunkIndex            = (*trunks.Registry)(nil)
	_ DIDLookup             = (*dids.Table)(nil)
)
