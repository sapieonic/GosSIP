# 0030. Crash recovery journal for live dialogs

- Status: Accepted; recovery re-checks journal entries against the current configuration, as
  amended by [0042](0042-robustness-and-flood-limits.md) item 11 (security audit 2026-12)
- Date: 2026-12-09
- Deciders: lead (go-live risk found by chaos testing)

## Context

A graceful stop ends every call (drain, ADR 0013). A crash does not: on SIGKILL, an OOM kill,
a panic or a host failure the edge restarts with no dialog state. Chaos testing showed what
that means with real traffic:

- Answered trunk legs stay up at the carrier, **billing**, until the carrier's own timers end
  them. Without RFC 4028 session timers (many trunks do not use them, ADR 0024) that can take
  hours.
- The consumer never gets the `hangup` / `inbound-status` of those calls, nor anything telling
  it the call is over.
- When the carrier later sends a BYE or re-INVITE for such a call, the new process answers 481
  and nothing more happens.

The trunk table is empty after a restart (consumers re-push, ADR 0003), so nothing but local
state can tell the edge where those calls went.

## Decision

1. **Journal answered calls.** When a call's dialog exists at the trunk (outbound: our ACK of
   the 2xx; inbound: as soon as our 200 is out, without waiting for the caller's ACK, which
   may take up to 64·T1 = 32 s while the caller's leg is already up and billable) the call
   actor hands an entry to the journal
   (`internal/journal`): everything needed to send an in-dialog BYE from another process
   (`dialog.Record`: Call-ID, local and remote tags, local and remote URIs, remote target,
   route set, transport, pinned destination, and for inbound TCP the redial address), plus
   what the final callback needs (call id, consumer, direction, trunk id, numbers, DID,
   SIP Call-ID, client_ref, timings, callback URLs, offer summary and the next callback
   sequence). It is written as `<spool>/journal/<call_id>.json`, mode 0600, atomically (temp
   file, fsync, rename, directory fsync). The entry is saved after the answer callback took its
   sequence, so it records the sequence the final callback will use (inbound calls have no
   answer callback). An inbound call whose ACK never comes ends like any other (BYE,
   `transport_error`) and its entry is deleted then; a crash before that ACK recovers it as
   answered, with `answered_at` the time of our 200.
2. **Off the hot path.** Save and Delete queue; a few writer goroutines (a call always
   on the same one, so its operations stay ordered) do the disk work. A Delete that overtakes a
   queued Save cancels it. The actor never fsyncs, the media path never touches the journal.
   One write costs about 0.7 ms on the development disk (`BenchmarkSave`), once per answered
   call. Save returns at once; Delete waits for its removal to be durable (item 4).
3. **CSeq: reserve, do not rewrite.** The record carries the dialog's local CSeq at
   confirmation plus `dialog.CSeqReserve` (2^20). Requests the dialog sends afterwards (session
   refreshes and their digest retries) stay inside the gap, so the recovered BYE is above every
   CSeq the trunk saw without rewriting the entry on each refresh. Each BYE retry uses the next
   CSeq.
4. **Delete before the hangup, durably.** When a call finishes, its entry is deleted first,
   before the hangup is emitted, and the actor waits until the removal is on disk (unlink and
   directory fsync, done by the call's writer behind whatever it was writing; bounded by 2 s,
   after which it logs a warning and carries on): a crash after the hangup is emitted can never
   end the call twice (a second BYE and a second final callback with `edge_restart`). This
   costs the ending call one queued unlink and fsync, about a millisecond, before its `hangup`;
   nothing on the media path. A crash before the removal is durable recovers the call: its BYE
   (usually answered 481) and its one final callback come from the recovery, as the call's own
   hangup was never emitted. (A crash between the delete and the hangup's delivery loses that
   hangup, exactly as before this ADR.)
5. **Recover before serving.** At start-up, after the callback outbox is restored (ADR 0028)
   and before the recording uploader scans the spool and before the control API serves,
   `session.Manager.RecoverDialogs` takes every entry and, 32 at a time:
   - sends BYE with `Reason: Q.850;cause=41;text="edge_restart"` to the pinned destination over
     the recorded transport (`dialog.Layer.ByeFromRecord`: built from the record, never added
     to the routing table, no credentials), 3 attempts of 2 s; a final non-2xx (481: the carrier
     had already ended it) is not retried. A 401/407 is not answered either (see Consequences)
     and is reported apart, as `bye_challenged`. The destinations are let through the SIP source
     filter for the duration (no trunk is configured yet, and their 200s would be dropped);
   - emits the final callback: `hangup` (outbound) or `inbound-status` (inbound), `status:
     completed`, the **new reason `edge_restart`**, `ended_by: system`, `answered: true`,
     `ended_at` = the restart time, `recording_pending` when the spool holds a recording for
     the call. The recording's stored callback sequence is raised above the hangup's
     (`recording.Spool.RaiseNextSequence`), so the uploader's start-up scan sends it after the
     hangup with the right sequence;
   - keeps the ended call readable with `GET /v1/calls/{id}`;
   - removes the entry. Recovery is bounded to 30 s; entries not reached stay for the next
     start. A corrupt entry is renamed `.corrupt` and logged, not recovered.
6. **Configuration.** `GOSSIP_DIALOG_JOURNAL` (default `true`) decides whether new calls are
   journaled. Entries left by an earlier run are recovered whatever its value.

## Contract addition

`edge_restart` is added to `common.json#/$defs/CallReason` (appended; additive for consumers
that ignore unknown reasons), with rows `edge_restart` (outbound) and `in_edge_restart`
(inbound) in `api/failure-mapping.md` §2 rule 1 / §3 and `fixtures/failure-mapping.json`, the
fixture `callback-hangup-completed-edge-restart.json`, and text in `openapi.yaml` and the
consumer guide. `talk_ms` and `duration_s` of such a call run from `answered_at` to the restart:
they include the downtime and are an approximate upper bound.

## Consequences

- An answered call cut by a crash is ended at the carrier within seconds of the restart instead
  of hours, and its consumer gets one final callback and, if recorded, the recording callback
  after it.
- Limits, documented in `docs/operations.md` ("Unplanned restart"):
  - only answered calls are journaled; ringing calls still get no callback;
  - a crash in the window between the 200 OK and the journal write (queue delay plus one
    fsync) still orphans that leg;
  - the spool must persist across restarts; a host replaced with an empty disk recovers
    nothing;
  - a target refresh after the answer is not journaled (the BYE uses the Contact at answer
    time; the destination is pinned anyway);
  - **a carrier that challenges BYE with digest (401/407) keeps the leg up** until its own
    timers end it: the recovery BYE carries no credentials and is not retried. Recovery runs
    before the control API serves, when the trunk registry is empty (consumers re-push trunks,
    and their credentials, on the new boot id, ADR 0003), and the journal deliberately holds no
    trunk passwords. The edge logs it at `warn` and reports it as `bye_challenged`; the consumer
    still gets its final callback. Session timers (ADR 0024) are the backstop. Answering the
    challenge would mean either writing trunk passwords to the spool or keeping entries until
    the consumer re-pushes the trunk and BYEing then; both are left until a trunk is seen to
    challenge BYE (spike check 2.18);
  - a restart long after the crash usually finds the leg already ended (481) and delivers the
    hangup late.
- The journal holds callback URLs (which may carry consumer tokens), numbers and call ids: it
  is protected like the rest of the spool (0600 files, 0700 directory).
- Two more fsyncs per answered call on the spool disk (the entry's write and its removal),
  and about a millisecond more between the end of an answered call and its `hangup`.

## Alternatives considered

- **Rely on session timers.** We cannot force a trunk to support them, and expiry is up to
  30 minutes with our own default (ADR 0024); it does nothing for the consumer.
- **Journal through the callback outbox (ADR 0028).** The outbox stores callbacks, not SIP
  dialog state, and ships only an in-memory store.
- **Rewrite the entry on every refresh** (exact CSeq, current remote target). More writes for a
  rare benefit; the reserved CSeq gap removes the need for the CSeq part.
- **An external store (Redis, SQL).** A new dependency and failure mode for a single-instance
  edge (ADR 0013) whose spool is already persistent.

## References

- ADR 0013 (single instance with drain), 0015 (own dialog layer), 0020 (call actor), 0024
  (session timers), 0026 (recording spool), 0028 (callback outbox).
- `internal/journal`, `internal/sip/dialog/record.go`, `internal/session/recover.go`,
  `internal/app/recovery.go`; tests listed in `docs/test-matrix.md`.
- RFC 3261 §12.2.1.1 (CSeq of in-dialog requests), RFC 3326 (Reason), ITU-T Q.850 cause 41
  (temporary failure).
- Prior art: SBCs and B2BUAs (for example Kamailio's dialog module with a database backend,
  FreeSWITCH's call recovery from its core database) persist dialog state to end or resume
  calls after a restart; we keep only what is needed to end the call cleanly.
