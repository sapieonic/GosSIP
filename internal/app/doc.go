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
// serves them. Stop is the graceful shutdown of ADR 0013: drain (refuse new calls, keep the
// deadline of a drain already started through POST /v1/admin/drain), wait for the live
// calls (ended with system_shutdown at the deadline), stop the uploader (unfinished uploads
// stay in the spool for the next start), flush callbacks (bounded), stop the REGISTER loops
// (best-effort un-REGISTER), close the dialog layer and the SIP stack, then shut the HTTP
// servers down.
//
// Inbound INVITEs go to the inbound router (setupInbound): source → trunk → DID → owning
// consumer's offer, then the call manager. Fallback clips are loaded from ClipsDir at New;
// a clip that cannot be read fails start-up.
package app
