package app

import (
	"context"
	"net/netip"

	"github.com/sapieonic/gossip/internal/session"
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
// filter is left to the registry again.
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
			if ip := ap.Addr().Unmap(); ap.IsValid() && !seen[ip] {
				seen[ip] = true
				prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
			}
		}
	}
	a.filter.Update(prefixes)
	defer a.filter.Update(nil)

	a.log.Warn("recovering calls a previous run left answered (crash or kill): ending their trunk legs",
		"calls", len(entries))
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), RecoveryTimeout)
	defer cancel()
	rep := a.calls.RecoverDialogs(rctx, entries, session.RecoverOptions{
		Byer:       a.layer,
		Recordings: a.spool,
		Done: func(callID string) {
			if err := a.journal.Remove(callID); err != nil {
				a.log.Error("removing a recovered journal entry", "call_id", callID, "error", err)
			}
		},
	})
	a.log.Warn("recovered calls of the previous run", "calls", rep.Calls, "bye_ok", rep.ByeOK,
		"bye_refused", rep.ByeRefused, "bye_challenged", rep.ByeChallenged, "bye_failed", rep.ByeFailed, "recordings_pending", rep.RecordingsPending,
		"left_for_next_start", len(entries)-rep.Calls)
}
