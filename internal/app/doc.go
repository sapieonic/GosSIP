// Package app builds the whole GosSIP edge from a validated configuration: the SIP stack
// and dialog layer, RTP ports, the trunk registry with its OPTIONS prober, REGISTER loops,
// limits, the DID table, callbacks, recording (spool, object store, uploader), the call
// manager and the HTTP control API, plus the ops endpoint (/metrics, /healthz).
//
// cmd/gossip and the end-to-end tests use the same constructor:
//
//	a, err := app.New(cfg, app.Options{Logger: log, Version: version})
//	if err != nil { ... }
//	if err := a.Start(ctx); err != nil { ... }
//	<-signal
//	_ = a.Stop(stopCtx)
//
// New binds every socket (SIP UDP and TCP, the control and ops listeners), so the
// accessors report real addresses even when the configuration asks for port 0; Start
// serves them. Stop is the graceful shutdown of ADR 0013: drain (refuse new calls; the
// deadline is the configured DrainDeadline, or a sooner one of a drain already started
// through POST /v1/admin/drain), wait for the live calls (ended with system_shutdown at the
// deadline; if Stop's ctx ends first, Stop ends them itself and waits ForceEndGrace for
// their BYE/CANCEL transactions and callbacks), stop the uploader (uploads in flight may
// finish within UploaderStopTimeout; the rest stays in the spool for the next start), flush
// callbacks (bounded by ShutdownCallbackFlush; drops are logged per consumer), stop the
// REGISTER loops (best-effort un-REGISTER), close the dialog layer and the SIP stack, then
// shut the HTTP servers down.
//
// Crash recovery (ADR 0030): New opens the dialog journal in SpoolDir/journal. With
// DialogJournal set the call manager journals every answered call; whatever the setting,
// Start first ends the calls a previous process left there (it died with them answered):
// after the callback outbox is restored and before the recording uploader scans the spool
// and before the control API serves, it sends each a BYE with Q.850 41 edge_restart (the
// pinned trunk addresses are let through the source filter meanwhile, as no trunk is
// configured yet) and its final callback, bounded by RecoveryTimeout.
//
// The last step of a successful Start sends every consumer one edge-started callback with
// the boot id (ADR 0044), so that they push their trunks and DIDs without polling. It comes
// after recovery and after the control API serves; the hangups of recovered calls have been
// queued by then, but the two are delivered independently and may arrive in either order.
// A New or Start that fails sends none. Stop gives up on one that is still being retried as
// soon as it closes the dispatcher.
//
// Inbound INVITEs go to the inbound router (setupInbound): source → trunk → DID → owning
// consumer's offer, then the call manager. Fallback clips are loaded from ClipsDir at New;
// a clip that cannot be read fails start-up.
package app
