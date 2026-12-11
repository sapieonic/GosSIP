package repush

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// HistoryLen is how many boot ids the loop remembers (§4.10).
const HistoryLen = 20

// DefaultInterval is the loop's period when Options.Interval is 0.
const DefaultInterval = 5 * time.Second

// MaxBackoff bounds the wait between re-pushes that keep failing on one boot id: after the
// n-th failure the loop waits Interval·2^(n-1), at most MaxBackoff. A new boot id re-pushes
// at once.
const MaxBackoff = 5 * time.Minute

// AuditFunc writes one audit line for an action of the loop (user "system").
type AuditFunc func(action string, attrs ...slog.Attr)

// Options configure New. Edge and Store are required.
type Options struct {
	Edge     edge.Client
	Store    model.Store
	Interval time.Duration    // SYNC_INTERVAL; default DefaultInterval
	Clock    func() time.Time // default time.Now
	Log      *slog.Logger     // default discard
	// Audit receives the loop's audit lines; default: Log at info with msg=audit, user=system.
	Audit AuditFunc
}

// Loop is the real Pusher: the boot-id loop and the serialised pushes (§4.4).
type Loop struct {
	o       Options
	trigger chan struct{}

	push sync.Mutex // held for every PUT of a trunk or DID: edits and re-pushes never interleave

	mu     sync.Mutex // guards status and the back-off below
	status Status
	// Back-off of a re-push that keeps failing on one boot id.
	failBoot  string
	failures  int
	nextRetry time.Time
}

var _ Pusher = (*Loop)(nil)

// New returns a loop; Run starts it. It registers Trigger with the edge client's OnBootID,
// so a new boot id on any response wakes the loop at once.
func New(o Options) (*Loop, error) {
	if o.Edge == nil || o.Store == nil {
		return nil, errors.New("repush: Edge and Store are required")
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Audit == nil {
		log := o.Log
		o.Audit = func(action string, attrs ...slog.Attr) {
			all := append([]slog.Attr{slog.String("user", "system"), slog.String("action", action)}, attrs...)
			log.LogAttrs(context.Background(), slog.LevelInfo, "audit", all...)
		}
	}
	l := &Loop{o: o, trigger: make(chan struct{}, 1)}
	o.Edge.OnBootID(func(string) { l.Trigger() })
	return l, nil
}

// Run checks the edge at once, then every interval and whenever triggered, until ctx ends.
func (l *Loop) Run(ctx context.Context) {
	t := time.NewTicker(l.o.Interval)
	defer t.Stop()
	for {
		l.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-l.trigger:
		}
	}
}

// Trigger asks the loop to check /v1/health now. It never blocks.
func (l *Loop) Trigger() {
	select {
	case l.trigger <- struct{}{}:
	default:
	}
}

// Status returns a copy of the loop's view.
func (l *Loop) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.status
	s.History = slices.Clone(s.History)
	return s
}

// Tick is one round of the loop: GET /v1/health, and a full re-push when the boot id is not
// the last one fully synced. Run calls it; tests call it directly.
func (l *Loop) Tick(ctx context.Context) {
	h, _, err := l.o.Edge.Health(ctx)
	now := l.o.Clock()
	if err != nil {
		l.mu.Lock()
		l.status.LastCheck = now
		l.mu.Unlock()
		l.o.Log.Warn("sync: health failed", "err", err)
		return
	}
	boot := h.BootId
	l.mu.Lock()
	l.status.BootID, l.status.Version, l.status.Draining, l.status.LastCheck = boot, h.Version, h.Draining, now
	if len(l.status.History) == 0 || l.status.History[0].BootID != boot {
		l.status.History = slices.Insert(l.status.History, 0, BootSeen{BootID: boot, Version: h.Version, FirstSeen: now})
		if len(l.status.History) > HistoryLen {
			l.status.History = l.status.History[:HistoryLen]
		}
	}
	synced := l.status.LastSynced == boot
	waiting := l.failBoot == boot && now.Before(l.nextRetry)
	l.mu.Unlock()
	if synced || waiting {
		return
	}
	okAll, firstErr := l.pushAll(ctx, boot)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status.LastPushOK, l.status.LastPushError = okAll, firstErr
	if okAll {
		l.status.LastSynced = boot
		l.failBoot, l.failures = "", 0
	} else {
		if l.failBoot != boot {
			l.failBoot, l.failures = boot, 0
		}
		l.failures++
		wait := MaxBackoff
		if l.failures <= 16 {
			wait = min(l.o.Interval<<(l.failures-1), MaxBackoff)
		}
		l.nextRetry = now.Add(wait)
	}
	for i := range l.status.History {
		if l.status.History[i].BootID == boot {
			l.status.History[i].PushOK, l.status.History[i].PushError = okAll, firstErr
			break
		}
	}
}

// pushAll PUTs every desired trunk (by id), then every desired DID (by number), under the
// push lock. Trunks that need their password re-entered are skipped (not a failure).
func (l *Loop) pushAll(ctx context.Context, boot string) (bool, string) {
	l.push.Lock()
	defer l.push.Unlock()
	okAll, firstErr := true, ""
	fail := func(what string, x edge.Exchange, err error) {
		okAll = false
		if firstErr == "" {
			firstErr = what + ": " + result(x, err)
		}
	}
	trunks := l.o.Store.DesiredTrunks()
	slices.SortFunc(trunks, func(a, b model.DesiredTrunk) int { return cmp.Compare(a.ID, b.ID) })
	for _, t := range trunks {
		if t.NeedsPassword {
			l.record("PUT /v1/trunks/"+t.ID, "skipped: password needed (re-enter it on the trunk form)", 0, nil)
			l.o.Audit("trunk.put", slog.String("trunk_id", t.ID), slog.String("result", "skipped_password_needed"), slog.String("boot_id", boot))
			continue
		}
		_, x, err := l.o.Edge.PutTrunk(ctx, t.ID, t.Body)
		l.note("trunk", t.ID, boot, "trunk.put", "trunk_id", x, err)
		if err != nil {
			fail("trunk "+t.ID, x, err)
		}
	}
	dids := l.o.Store.DesiredDIDs()
	slices.SortFunc(dids, func(a, b model.DesiredDID) int { return cmp.Compare(a.Number, b.Number) })
	for _, d := range dids {
		_, x, err := l.o.Edge.PutDID(ctx, d.Number, d.Body)
		l.note("DID", d.Number, boot, "did.put", "did", x, err)
		if err != nil {
			fail("DID "+d.Number, x, err)
		}
	}
	return okAll, firstErr
}

func (l *Loop) note(kind, id, boot, action, attr string, x edge.Exchange, err error) {
	res := result(x, err)
	l.record(x.Method+" "+x.Path, fmt.Sprintf("re-push of %s %s on %s: %s", kind, id, boot, res), x.Status, x.RespBody)
	l.o.Audit(action, slog.String(attr, id), slog.String("result", res), slog.String("boot_id", boot))
}

func (l *Loop) record(name, summary string, status int, raw []byte) {
	l.o.Store.AppendEvent(model.Event{
		At: l.o.Clock(), Kind: model.EventSync, Name: name, Summary: summary,
		HTTPStatus: status, Trusted: true, Raw: model.Redact(raw),
	})
}

// result is the audit "result" of an exchange: the error code, the HTTP status, or
// "transport_error".
func result(x edge.Exchange, err error) string {
	switch {
	case x.Err != nil:
		return string(x.Err.Error.Code)
	case x.Status != 0:
		return strconv.Itoa(x.Status)
	case err != nil:
		return "transport_error"
	}
	return "ok"
}

// SaveTrunk PUTs one trunk and keeps it as desired, under the push lock (the trunk pages).
func (l *Loop) SaveTrunk(ctx context.Context, t model.DesiredTrunk) (edge.Exchange, error) {
	l.push.Lock()
	defer l.push.Unlock()
	_, x, err := l.o.Edge.PutTrunk(ctx, t.ID, t.Body)
	return save(x, err, func() error { return l.o.Store.PutDesiredTrunk(t) })
}

// SaveDID PUTs one DID and keeps it as desired, under the push lock (the DID pages).
func (l *Loop) SaveDID(ctx context.Context, d model.DesiredDID) (edge.Exchange, error) {
	l.push.Lock()
	defer l.push.Unlock()
	_, x, err := l.o.Edge.PutDID(ctx, d.Number, d.Body)
	return save(x, err, func() error { return l.o.Store.PutDesiredDID(d) })
}

// DeleteTrunk DELETEs one trunk and forgets it as desired, under the push lock.
func (l *Loop) DeleteTrunk(ctx context.Context, id string) (edge.Exchange, error) {
	l.push.Lock()
	defer l.push.Unlock()
	x, err := l.o.Edge.DeleteTrunk(ctx, id)
	return forget(x, err, func() { l.o.Store.DeleteDesiredTrunk(id) })
}

// DeleteDID DELETEs one DID and forgets it as desired, under the push lock.
func (l *Loop) DeleteDID(ctx context.Context, number string) (edge.Exchange, error) {
	l.push.Lock()
	defer l.push.Unlock()
	x, err := l.o.Edge.DeleteDID(ctx, number)
	return forget(x, err, func() { l.o.Store.DeleteDesiredDID(number) })
}
