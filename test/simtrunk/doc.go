// Package simtrunk is a scriptable simulated SIP trunk for end-to-end tests.
//
// It is an independent oracle: it is built on sipgo, pion and icholy/digest
// directly and imports nothing from internal/. A Trunk binds one IP address
// (UDP and TCP, port 0 allowed) and plays three roles:
//
//   - Carrier for outbound calls: every INVITE it receives runs a Script
//     chosen by the called number (the To user, else the Request-URI user),
//     or the default script.
//   - Carrier for inbound calls: Dial places a call towards the service,
//     then Cancel, Bye, SendDTMF and SendInDialog drive it.
//   - Registrar: with Options.Registrar it answers REGISTER with digest
//     authentication and expiry handling.
//
// Every SIP message it sends or receives is recorded (including the ones
// sipgo sends by itself, such as 100 Trying and 487), with per-call RTP
// statistics. All accessors are safe for concurrent use; the Wait helpers
// block until a predicate holds, re-evaluating it after every change.
//
// Run trunks on 127.0.0.2, 127.0.0.3, ... to get distinct source IPs (an
// allowed and an unknown trunk, for example).
//
// # Profiles
//
// ProfileAggregatorDigest and ProfileTelcoIPAuth bundle Options and Script
// templates that approximate the two trunk shapes GosSIP targets first (a
// digest-authenticated aggregator such as VoBiz, and a carrier SBC with IP
// authentication). They are approximations for tests, not records of real
// provider behaviour; docs/spike-checklist.md lists what to confirm.
//
// # Example
//
//	tr, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1"})
//	if err != nil { t.Fatal(err) }
//	defer tr.Close()
//
//	tr.SetScript("+919800000001", simtrunk.Answer(50*time.Millisecond))
//	tr.SetScript("+919800000002", simtrunk.Busy())
//	tr.SetScript("+919800000003", simtrunk.Script{
//		Provisionals: []simtrunk.Provisional{{Code: 183, SDP: true}},
//		Final:        simtrunk.Final{Code: 200, After: 100 * time.Millisecond},
//		Media:        simtrunk.Media{DTMF: []simtrunk.DTMF{{Digit: '5', At: 200 * time.Millisecond}}},
//		ByeAfter:     time.Second,
//		ByeQ850:      16,
//	})
//
//	// Point the service's trunk at tr.UDPAddr() (or tr.TCPAddr()), dial
//	// +919800000001 through the control API, then:
//	call, err := tr.WaitCall(ctx, func(c *simtrunk.Call) bool { return c.State().To == "+919800000001" })
//	st, err := call.WaitState(ctx, func(s simtrunk.CallState) bool { return s.Acked })
//	rtp, err := call.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.PacketsRecv >= 10 })
//	_, err = call.WaitMessage(ctx, simtrunk.Received(sip.BYE))
//	st, err = call.WaitEnded(ctx) // st.EndedBy == "peer"
//
//	// Inbound: a second trunk on another IP calls the service.
//	in, _ := simtrunk.New(simtrunk.Options{IP: "127.0.0.2"})
//	c, err := in.Dial(ctx, simtrunk.DialOptions{Target: serviceAddr, To: "+918000000001"})
//	st, err = c.WaitState(ctx, func(s simtrunk.CallState) bool { return s.FinalCode != 0 })
//	_ = c.SendDTMF("12#", 0)
//	_ = c.Bye(ctx, 16)
//
// Delays in scripts are real time. Keep them short in tests.
package simtrunk
