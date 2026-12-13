package trunks

import (
	"context"
	"math/rand/v2"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// ProbeObserver receives the outcome of every OPTIONS and REGISTER probe of a
// trunk, scheduled or manual (Check), for metrics. Probes cut short because the
// trunk was replaced or deleted, or the registry closed, are not reported. It
// is called from the probe's goroutine and must not block.
type ProbeObserver func(key core.TrunkKey, kind ProbeKind, out Outcome)

// SetProbeObserver sets (or, with nil, removes) the ProbeObserver. Set it before
// trunks are put so that no probe is missed.
func (r *Registry) SetProbeObserver(f ProbeObserver) {
	if f == nil {
		r.onProbe.Store(nil)
		return
	}
	r.onProbe.Store(&f)
}

// flight is one probe in progress. Everyone who wants a probe of the same
// kind on the same trunk while it runs waits for it instead of sending
// another (api/openapi.yaml, POST /v1/trunks/{id}/check).
type flight struct {
	kind  ProbeKind
	done  chan struct{}
	out   Outcome   // set before done is closed
	at    time.Time // when the outcome arrived
	state State     // trunk state after the outcome
}

// defaultJitter spreads the first probe uniformly over one interval (so a
// restart or a bulk push does not burst, PA-8) and then probes every
// interval ± 10 %.
func defaultJitter(interval time.Duration, first bool) time.Duration {
	if interval <= 0 {
		return 0
	}
	if first {
		return rand.N(interval) //nolint:gosec // G404: scheduling jitter, not security
	}
	spread := interval / 10
	if spread <= 0 {
		return interval
	}
	return interval - spread + rand.N(2*spread+1) //nolint:gosec // G404: scheduling jitter, not security
}

// startLocked gives a new record its context and, when OPTIONS probing is
// enabled, its probe loop. Called with r.mu held for writing.
func (r *Registry) startLocked(rec *record) {
	rec.ctx, rec.cancel = context.WithCancel(r.ctx)
	if r.closed || r.cfg.Prober == nil || !rec.settings.Options.Enabled {
		return
	}
	r.wg.Add(1)
	go r.loop(rec.ctx, rec.key, rec.gen, rec.settings.Options.Interval)
}

// stopLocked stops a record's loop and cancels its probes in progress.
// Called with r.mu held for writing.
func (r *Registry) stopLocked(rec *record) {
	if rec.cancel != nil {
		rec.cancel()
	}
}

// loop probes one generation of one trunk until its context ends.
func (r *Registry) loop(ctx context.Context, key core.TrunkKey, gen uint64, interval time.Duration) {
	defer r.wg.Done()
	defer core.Contain(r.log, core.ComponentTrunks, "panic in a trunk probe loop") // audit DOS-7
	first := true
	for {
		wait := r.cfg.Jitter(interval, first)
		first = false
		select {
		case <-ctx.Done():
			return
		case <-r.cfg.Clock.After(wait):
		}
		r.mu.Lock()
		rec, ok := r.trunks[key]
		if !ok || rec.gen != gen {
			r.mu.Unlock()
			return
		}
		f := r.flightLocked(rec, KindOptions) //nolint:contextcheck // probes run on the record's context
		r.mu.Unlock()
		if f == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-f.done:
		}
	}
}

// flightLocked returns the probe of this kind in progress on rec, starting
// one if there is none. It returns nil once the registry is closed. Called
// with r.mu held for writing.
func (r *Registry) flightLocked(rec *record, kind ProbeKind) *flight {
	if f := rec.flights[kind]; f != nil {
		return f
	}
	if r.closed {
		return nil
	}
	f := &flight{kind: kind, done: make(chan struct{})}
	rec.flights[kind] = f
	r.wg.Add(1)
	go r.fly(rec, rec.target(), f)
	return f
}

// fly runs one probe and applies its outcome to the trunk, unless the trunk
// was replaced, deleted or the registry closed meanwhile (a probe cut short
// by us is not the trunk's failure).
func (r *Registry) fly(rec *record, target Target, f *flight) {
	defer r.wg.Done()
	ctx, cancel := context.WithTimeout(rec.ctx, r.cfg.CheckTimeout)
	out := r.probe(ctx, target, f.kind)
	cancel()
	at := r.now()

	r.mu.Lock()
	from := rec.health.State
	current := rec.ctx.Err() == nil && r.trunks[rec.key] == rec
	if current {
		rec.health = rec.health.apply(out, at)
	}
	to := rec.health.State
	f.out, f.at, f.state = out, at, to
	delete(rec.flights, f.kind)
	r.mu.Unlock()
	close(f.done)
	if obs := r.onProbe.Load(); obs != nil && current {
		(*obs)(rec.key, f.kind, out)
	}

	log := r.log.With("consumer", rec.key.Consumer, "trunk", rec.key.ID, "kind", f.kind,
		"result", out.Result, "sip_status", out.SIPStatus, "rtt", out.RTT)
	if out.Err != nil {
		log = log.With("error", out.Err)
	}
	if from == to {
		log.Debug("trunk probed")
		return
	}
	log.Info("trunk state changed", "from", from, "to", to)
	if r.cfg.OnStateChange != nil {
		r.cfg.OnStateChange(rec.key, StateChange{From: from, To: to, Outcome: out, At: at})
	}
}

// probe runs one probe. A panic in it (it parses the trunk's response) is logged, counted
// (sip_panics_total{component="trunks"}) and makes the probe an error, so the flight still
// completes and the trunk's loop goes on (audit DOS-7, ADR 0042).
func (r *Registry) probe(ctx context.Context, target Target, kind ProbeKind) (out Outcome) {
	defer func() {
		if pe := core.Contained(r.log, core.ComponentTrunks, "panic in a trunk probe", recover()); pe != nil {
			out = Outcome{Result: ResultError, Err: pe}
		}
	}()
	return r.cfg.Prober.Probe(ctx, target, kind)
}

// Check probes consumer c's trunk id now, with one OPTIONS, or one REGISTER
// when register.enabled, waits for the result (at most Config.CheckTimeout)
// and returns it. A probe of that kind already in progress is waited for
// instead. The outcome updates the trunk's state like a scheduled probe.
// Errors: ErrNotFound, or the context's error when ctx ends first.
//
// The probe is traced as a trunk.check span, a child of ctx's span (the
// request's), with trunk_id, kind and result (design §2.1).
func (r *Registry) Check(ctx context.Context, c core.ConsumerID, id string) (CheckResult, error) {
	key := core.TrunkKey{Consumer: c, ID: id}
	r.mu.Lock()
	rec, ok := r.trunks[key]
	if !ok {
		r.mu.Unlock()
		return CheckResult{}, ErrNotFound
	}
	kind := KindOptions
	if rec.settings.Register.Enabled {
		kind = KindRegister
	}
	var f *flight
	if r.cfg.Prober != nil {
		f = r.flightLocked(rec, kind) //nolint:contextcheck // a caller going away must not cut the probe short
	}
	state := rec.health.State
	r.mu.Unlock()

	_, span := telemetry.Tracer(r.cfg.TracerProvider).Start(ctx, "trunk.check")
	defer span.End()
	traced := span.IsRecording()
	if traced {
		span.SetAttributes(attribute.String("trunk_id", id), attribute.String("kind", string(kind)))
	}
	if f == nil {
		if traced {
			span.SetAttributes(attribute.String("result", string(ResultError)))
		}
		return CheckResult{
			TrunkID: id, Kind: kind, Result: ResultError,
			CheckedAt: Timestamp(r.now()), TrunkState: state,
		}, nil
	}
	select {
	case <-ctx.Done():
		span.SetStatus(codes.Error, "caller gone")
		return CheckResult{}, ctx.Err()
	case <-f.done:
	}
	if traced {
		span.SetAttributes(attribute.String("result", string(f.out.Result)))
		if f.out.SIPStatus != 0 {
			span.SetAttributes(attribute.Int("sip_status", f.out.SIPStatus))
		}
	}
	res := CheckResult{
		TrunkID:    id,
		Kind:       kind,
		Result:     f.out.Result,
		SIPStatus:  nullableInt(f.out.SIPStatus),
		RTTMs:      rttMs(f.out),
		CheckedAt:  Timestamp(f.at),
		TrunkState: f.state,
	}
	return res, nil
}
