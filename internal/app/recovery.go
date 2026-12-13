package app

import (
	"context"
	"net/netip"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/session"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// dialogJournal is the call manager's journal: nil (no interface holding a nil pointer)
// when GOSSIP_DIALOG_JOURNAL is off.
func (a *App) dialogJournal() session.DialogJournal {
	if !a.cfg.DialogJournal {
		return nil
	}
	return a.journal
}

// recoverDialogs ends the calls a previous process left in the journal (ADR 0030). The
// trunk registry is empty at this point, so the source filter would drop the trunks'
// answers to our BYEs: their pinned addresses are allowed while recovery runs, then the
// filter is left to the registry again. The journal is trusted for its shape only: an
// address the trunk guard refuses (not public, or the edge's own, unless the
// private-trunk development switch allows it) is neither allowed nor sent a BYE
// (audit COV-1, ADR 0042).
func (a *App) recoverDialogs(ctx context.Context) {
	entries, err := a.journal.Load()
	if err != nil {
		a.log.Error("dialog journal not read; calls of the previous run are not recovered", "error", err)
		return
	}
	if len(entries) == 0 {
		return
	}
	var prefixes []netip.Prefix
	seen := map[netip.Addr]bool{}
	for _, e := range entries {
		for _, ap := range []netip.AddrPort{e.Dialog.Dest, e.Dialog.Redial} {
			if ip := ap.Addr().Unmap(); ap.IsValid() && !seen[ip] && a.trunkGuard.DestinationProblem(ip) == "" {
				seen[ip] = true
				prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
			}
		}
	}
	a.filter.Update(prefixes)
	defer a.filter.Update(nil)

	// journal.recover (a root) covers the recovery; each call's call.recover span joins
	// the crashed call's trace and links here (ADR 0034 item 9).
	rctx, span := telemetry.Tracer(a.opts.OTel.TracerProvider()).Start(context.WithoutCancel(ctx), "journal.recover",
		trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindInternal))
	defer span.End()
	log := telemetry.LoggerWithSpan(a.log, span.SpanContext())
	log.Warn("recovering calls a previous run left answered (crash or kill): ending their trunk legs",
		"calls", len(entries))
	rctx, cancel := context.WithTimeout(rctx, RecoveryTimeout)
	defer cancel()
	rep := a.calls.RecoverDialogs(rctx, entries, session.RecoverOptions{
		Byer:        a.layer,
		Recordings:  a.spool,
		DestProblem: a.trunkGuard.DestinationProblem,
		Done: func(callID string) {
			if err := a.journal.Remove(callID); err != nil {
				log.Error("removing a recovered journal entry", "call_id", callID, "error", err)
			}
		},
		Link: span.SpanContext(),
	})
	left := len(entries) - rep.Calls
	log.Warn("recovered calls of the previous run", "calls", rep.Calls, "bye_ok", rep.ByeOK,
		"bye_refused", rep.ByeRefused, "bye_challenged", rep.ByeChallenged, "bye_failed", rep.ByeFailed, "bye_skipped", rep.ByeSkipped, "recordings_pending", rep.RecordingsPending,
		"left_for_next_start", left)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.Int("calls", rep.Calls), attribute.Int("bye_ok", rep.ByeOK),
			attribute.Int("bye_refused", rep.ByeRefused), attribute.Int("bye_challenged", rep.ByeChallenged),
			attribute.Int("bye_failed", rep.ByeFailed), attribute.Int("bye_skipped", rep.ByeSkipped),
			attribute.Int("recordings_pending", rep.RecordingsPending),
			attribute.Int("left_for_next_start", left))
	}
}
