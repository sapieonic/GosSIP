// Package fakeconsumer plays a consumer product (Agency or voice-core) in end-to-end tests.
//
// It is an independent oracle built from the v1 contracts in api/, not from the edge's
// implementation: signatures are checked with internal/signing's Verifier (the reference
// implementation of api/signing.md, proven by the vectors), bodies and frames with
// internal/contract (the JSON Schemas and the OpenAPI document), and the control API is
// driven through the generated client in internal/control/api. It must not import the
// edge's callbacks, ws, session or other runtime packages.
//
// One Consumer runs one plain-HTTP httptest server (run the edge with insecure URLs allowed)
// with three kinds of endpoint, each under a label so a test can tell URLs apart:
//
//   - CallbackURLFor(label): the callback receiver. Every request must be signed (else 401
//     and a Rejection), its body must validate against schemas/callback-*.json (else 400 and
//     a Violation), and per call the first delivery of each event_id must carry the next
//     sequence (gaps and reordering are Violations). Retries of an event_id are recorded
//     once. FailCallbacks injects 5xx answers or delays to exercise retries. The edge's own
//     edge-started events belong to no call and are recorded apart (EdgeStarts,
//     WaitEdgeStart), so Events("") still means every call's events.
//   - OfferURLFor(label): the inbound offer endpoint, verified and validated the same way,
//     answered by an OfferPolicy: c.Stream(...), Reject(486), Slow(5*time.Second, p),
//     InvalidJSON(), RawReply(status, body). The default streams to StreamURL(call_id).
//   - StreamURL(label): the media WebSocket endpoint. The upgrade must be signed (else 401);
//     every edge frame is validated (ConsumerToEdge frames we send are checked too), and the
//     socket order rules (start first with sequence 1, increasing sequence, non-decreasing
//     timestamp, nothing after stop, close code 1000) are checked. A Stream can play audio,
//     send marks and clear, echo, close (abruptly or not); StreamBehaviour can refuse or delay
//     the upgrade, skip the sub-protocol, never read (back-pressure) or refuse the edge's
//     reconnects. After a drop the edge reconnects (ADR 0027): the next socket of the call
//     must start resumed, naming the previous socket's stream_id, never going back in media
//     time (CallStreams, WaitStreamN, Stream.Resumed).
//
// Violations and Rejections fail the test at cleanup unless Options.NoAutoFail is set or the
// test takes them with TakeViolations / TakeRejections.
//
// Usage in an end-to-end test:
//
//	agency := fakeconsumer.New(t, fakeconsumer.Options{ConsumerID: "agency"})
//	// configure the edge: consumer agency, agency.Secrets(), agency.Token(),
//	// callback URL agency.CallbackURL(), allowed prefixes agency.URLPrefix(), insecure URLs on.
//	ctl := agency.Control(edgeControlURL)
//	res, err := ctl.Dial(ctx, api.CallCreateRequest{
//		To: "+919812345678", From: "+918045671234", TrunkId: "sim-1",
//		StreamUrl: agency.StreamURL("call-a"),
//	}, "idem-1")
//	// res.StatusCode() == 201, res.JSON201.Id is the call id
//	callID := res.JSON201.Id
//	if _, err := agency.WaitEvent(ctx, callID, "answer"); err != nil { t.Fatal(err) }
//	s, _ := agency.WaitStream(ctx, "call-a")
//	_ = s.PlayAudio(ctx, 200, 1000, fakeconsumer.SilenceByte)
//	_ = s.SendMark(ctx, "m1")
//	_, _ = s.WaitFrame(ctx, fakeconsumer.IsMark("m1"))
//	_, _ = ctl.Hangup(ctx, callID)
//	ev, _ := agency.WaitHangup(ctx, callID) // ev.Status(), ev.Reason(), ev.Decode(&api.CallbackHangup{})
package fakeconsumer
