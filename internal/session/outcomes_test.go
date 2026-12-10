package session

import (
	"errors"
	"testing"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/media"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/ws"
)

// scenario drives one call to the given ending through the fakes and returns its id plus
// what the edge must have sent (Reason in CANCEL/BYE) and the stop frame reason ("" when
// no socket was open).
type scenario func(r *rig, code, q850 int) (id string, sent *sip.Reason, stop ws.StopReason)

func wantCancel(r *rig, d *fakeDialog) sip.Reason {
	r.t.Helper()
	eventually(r.t, "CANCEL", func() bool { return len(d.cancelReasons()) > 0 })
	return d.cancelReasons()[0]
}

func wantBye(r *rig, d *fakeDialog) sip.Reason {
	r.t.Helper()
	eventually(r.t, "BYE", func() bool { return len(d.byeReasons()) > 0 })
	return d.byeReasons()[0]
}

func or(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// lastStop returns the stop reason of the call's socket once it was stopped.
func (r *rig) lastStop() ws.StopReason {
	r.t.Helper()
	socks := r.socks.all()
	if len(socks) == 0 {
		return ""
	}
	s := socks[len(socks)-1]
	eventually(r.t, "socket stop", func() bool { return len(s.stopReasons()) > 0 })
	return s.stopReasons()[0]
}

var scenarios = map[Ending]scenario{
	EndFinalResponse: func(r *rig, code, q850 int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		d.push(dialog.Failed{Code: code, Q850: q850})
		return id, nil, ""
	},
	EndRemoteBye: func(r *rig, _, q850 int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.answer(d)
		d.push(dialog.RemoteBye{Q850: q850})
		return id, nil, r.lastStop()
	},
	EndConsumerDeleteBeforeAnswer: func(r *rig, code, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		v, err := r.m.Hangup(agency, id)
		if err != nil || v.State != core.StateEnding {
			r.t.Fatalf("hangup: %v %s", err, v.State)
		}
		reason := wantCancel(r, d)
		d.push(dialog.Canceled{Code: or(code, 487)})
		return id, &reason, ""
	},
	EndConsumerDeleteCrossed200: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		if _, err := r.m.Hangup(agency, id); err != nil {
			r.t.Fatal(err)
		}
		reason := wantCancel(r, d)
		d.push(answered(0, false)) // queued before the layer saw our CANCEL
		d.push(dialog.Canceled{Code: 200, Crossed: true})
		return id, &reason, ""
	},
	EndConsumerDeleteAfterAnswer: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.answer(d)
		if _, err := r.m.Hangup(agency, id); err != nil {
			r.t.Fatal(err)
		}
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
	EndRingTimeout: func(r *rig, code, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.clock.Advance(DefaultRingTimeout)
		reason := wantCancel(r, d)
		d.push(dialog.Canceled{Code: or(code, 487)})
		return id, &reason, ""
	},
	EndRingTimeoutNoFinal: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.clock.Advance(DefaultRingTimeout)
		reason := wantCancel(r, d)
		d.push(dialog.Canceled{Code: 0})
		return id, &reason, ""
	},
	EndRingTimeoutCrossed200: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.clock.Advance(DefaultRingTimeout)
		reason := wantCancel(r, d)
		d.push(answered(0, false))
		d.push(dialog.Canceled{Code: 200, Crossed: true})
		return id, &reason, ""
	},
	EndMaxDuration: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		req := baseReq()
		req.MaxDuration = 600e9
		id, d := r.connect(req)
		r.answer(d)
		r.clock.Advance(req.MaxDuration)
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
	EndMediaTimeout: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		b := r.answer(d)
		b.result <- media.ErrMediaTimeout
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
	EndSessionExpired: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.answer(d)
		d.push(dialog.SessionExpired{})
		return id, nil, r.lastStop()
	},
	EndStreamLost: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		b := r.answer(d)
		b.result <- errors.Join(media.ErrStreamLost, ws.ErrPeerClosed)
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
	EndStreamUnavailable: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		r.socks.err = ws.ErrUnavailable
		id, d := r.connect(baseReq())
		d.push(answered(0, false))
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, ""
	},
	EndDrainAnswered: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.answer(d)
		r.m.Drain(r.clock.Now())
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
	EndDrainUnanswered: func(r *rig, code, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.m.Drain(r.clock.Now())
		reason := wantCancel(r, d)
		d.push(dialog.Canceled{Code: or(code, 487)})
		return id, &reason, ""
	},
	EndTransportErrorBeforeAnswer: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		d.push(dialog.TransportError{Err: dialog.ErrConnectionLost})
		return id, nil, ""
	},
	EndTransportErrorAfterAnswer: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		r.answer(d)
		d.push(dialog.TransportError{Err: dialog.ErrConnectionLost, Answered: true})
		return id, nil, r.lastStop()
	},
	EndInternalErrorBeforeAnswer: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		d.closeStream() // the layer went away
		return id, nil, ""
	},
	EndAnswerUnusable: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		d.push(dialog.AnswerUnusable{Err: dialog.ErrAnswerSDP}) // the layer ACKed and BYEd the 200
		return id, nil, ""
	},
	EndInternalErrorAfterAnswer: func(r *rig, _, _ int) (string, *sip.Reason, ws.StopReason) {
		id, d := r.connect(baseReq())
		b := r.answer(d)
		b.result <- media.ErrTrunkClosed
		reason := wantBye(r, d)
		d.push(dialog.ByeCompleted{Code: 200})
		return id, &reason, r.lastStop()
	},
}

// wantSent is the Reason header the edge sends for each rule-1 ending (failure-mapping §2).
var wantSent = map[Ending]string{
	EndConsumerDeleteBeforeAnswer: `Q.850;cause=16;text="consumer_hangup"`,
	EndConsumerDeleteCrossed200:   `Q.850;cause=16;text="consumer_hangup"`,
	EndConsumerDeleteAfterAnswer:  `Q.850;cause=16;text="consumer_hangup"`,
	EndRingTimeout:                `Q.850;cause=19;text="ring_timeout"`,
	EndRingTimeoutNoFinal:         `Q.850;cause=19;text="ring_timeout"`,
	EndRingTimeoutCrossed200:      `Q.850;cause=19;text="ring_timeout"`,
	EndMaxDuration:                `Q.850;cause=16;text="max_duration"`,
	EndMediaTimeout:               `Q.850;cause=16;text="media_timeout"`,
	EndStreamLost:                 `Q.850;cause=16;text="stream_lost"`,
	EndStreamUnavailable:          `Q.850;cause=16;text="stream_unavailable"`,
	EndDrainAnswered:              `Q.850;cause=41;text="system_shutdown"`,
	EndDrainUnanswered:            `Q.850;cause=41;text="system_shutdown"`,
	EndInternalErrorAfterAnswer:   `Q.850;cause=41;text="internal_error"`,
}

var wantStop = map[Ending]ws.StopReason{
	EndRemoteBye:                 ws.StopRemoteHangup,
	EndConsumerDeleteAfterAnswer: ws.StopConsumerHangup,
	EndMaxDuration:               ws.StopMaxDuration,
	EndMediaTimeout:              ws.StopMediaTimeout,
	EndDrainAnswered:             ws.StopSystemShutdown,
	EndSessionExpired:            ws.StopSessionExpired,
	EndStreamLost:                ws.StopStreamLost,
	EndTransportErrorAfterAnswer: ws.StopTransportError,
	EndInternalErrorAfterAnswer:  ws.StopInternalError,
}

// TestCallOutcomes runs every outbound call_outcomes row of
// api/fixtures/failure-mapping.json through a real actor with fake SIP and media.
func TestCallOutcomes(t *testing.T) {
	f := loadFixture(t)
	seen := map[Ending]bool{}
	for _, row := range f.CallOutcomes {
		if row.Direction != core.DirectionOutbound {
			continue
		}
		sc, ok := scenarios[row.Context]
		if !ok {
			t.Errorf("%s: no scenario for context %s", row.ID, row.Context)
			continue
		}
		seen[row.Context] = true
		t.Run(row.ID, func(t *testing.T) {
			r := newRig(t)
			code, q := 0, 0
			if row.SIPStatus != nil {
				code = *row.SIPStatus
			}
			if row.Q850 != nil {
				q = *row.Q850
			}
			id, sent, stop := sc(r, code, q)
			v := r.waitEnded(id)
			wantReason := core.ReasonNone
			if row.ExpectReason != nil {
				wantReason = *row.ExpectReason
			}
			if v.Status != row.ExpectStatus || v.Reason != wantReason || v.EndedBy != row.ExpectEndedBy || v.Answered != row.ExpectAnswered {
				t.Fatalf("view %s/%q/%s answered=%v, want %s/%q/%s answered=%v",
					v.Status, v.Reason, v.EndedBy, v.Answered, row.ExpectStatus, wantReason, row.ExpectEndedBy, row.ExpectAnswered)
			}
			h := r.oneHangup(id)
			if h.Status != v.Status || h.Reason != v.Reason || h.EndedBy != v.EndedBy || h.Answered != v.Answered {
				t.Fatalf("hangup %+v differs from view", h.Outcome)
			}
			checkHangupFields(t, row.Context, h, v, code, q)
			validateEvents(t, r.cbs.forCall(id))
			if want := wantSent[row.Context]; want != "" {
				if sent == nil || sent.String() != want {
					t.Fatalf("sent Reason %v, want %s", sent, want)
				}
			}
			if want := wantStop[row.Context]; want != "" && stop != want {
				t.Fatalf("stop reason %q, want %q", stop, want)
			}
			r.checkReleased()
		})
	}
	for e := range scenarios {
		if !seen[e] {
			t.Errorf("scenario %s has no fixture row", e)
		}
	}
}

func checkHangupFields(t *testing.T, ctx Ending, h *callbacks.Hangup, v CallView, code, q int) {
	t.Helper()
	if h.CallID != v.ID || h.Consumer != agency || h.SIPCallID != v.SIPCallID || h.To != v.To || h.From != v.From || h.TrunkID != trunkID {
		t.Fatalf("hangup envelope/leg %+v %+v", h.Envelope, h.Leg)
	}
	if h.ClientRef == nil || *h.ClientRef != "lead-1" {
		t.Fatalf("client_ref %v", h.ClientRef)
	}
	if h.Timings.CreatedAt.IsZero() || h.Timings.EndedAt.IsZero() {
		t.Fatalf("timings %+v", h.Timings)
	}
	if h.Answered != !h.Timings.AnsweredAt.IsZero() {
		t.Fatalf("answered %v with answered_at %v", h.Answered, h.Timings.AnsweredAt)
	}
	if !h.Answered && (h.TalkMS != 0 || h.DurationS != 0) {
		t.Fatalf("talk time on unanswered call: %+v", h.Outcome)
	}
	switch ctx {
	case EndFinalResponse:
		if h.SIPStatus != code {
			t.Fatalf("sip_status %d, want %d", h.SIPStatus, code)
		}
		if (q != 0) != (h.Q850 != nil) || (h.Q850 != nil && *h.Q850 != q) {
			t.Fatalf("q850 %v, want %d", h.Q850, q)
		}
	case EndAnswerUnusable:
		if h.SIPStatus != 0 || h.Q850 != nil {
			t.Fatalf("sip_status %d q850 %v, want null and null", h.SIPStatus, h.Q850)
		}
	case EndRemoteBye:
		if h.SIPStatus != 0 || (q != 0) != (h.Q850 != nil) {
			t.Fatalf("sip_status %d q850 %v", h.SIPStatus, h.Q850)
		}
	case EndConsumerDeleteBeforeAnswer, EndRingTimeout, EndDrainUnanswered:
		if h.SIPStatus != or(code, 487) || h.Q850 != nil {
			t.Fatalf("sip_status %d q850 %v, want %d and null", h.SIPStatus, h.Q850, or(code, 487))
		}
	default:
		if h.Q850 != nil {
			t.Fatalf("q850 %v for an edge-ended call", h.Q850)
		}
	}
}

// validateEvents checks every callback of the call against api/schemas (event ids and
// sequences are the dispatcher's job; they are filled here).
func validateEvents(t *testing.T, evs []callbacks.Event) {
	t.Helper()
	set, err := contract.Schemas()
	if err != nil {
		t.Fatal(err)
	}
	for i, ev := range evs {
		h := *ev.Header()
		ev.Header().EventID = callbacks.NewEventID()
		ev.Header().Sequence = int64(i + 1)
		body, err := callbacks.Encode(ev)
		*ev.Header() = h
		if err != nil {
			t.Fatal(err)
		}
		if err := set.Validate("callback-"+string(ev.Name())+".json", body); err != nil {
			t.Fatalf("%s: %v\n%s", ev.Name(), err, body)
		}
	}
}

// TestStopReasonPerEnding: every ending sends a stop reason of the contract, system_shutdown
// only for a drain (ws-stop.json defines it as the drain deadline), and an ending the edge
// decides sends the same reason whichever path decides it.
func TestStopReasonPerEnding(t *testing.T) {
	for e := range fixed {
		got := stopFor(e)
		if !got.Valid() {
			t.Errorf("%s: stop reason %q is not in ws-stop.json", e, got)
		}
		drain := e == EndDrainAnswered || e == EndDrainUnanswered
		// No media socket exists for these: no offer was answered, or the call was
		// ended by the next start (ADR 0030).
		noSocket := e == EndInboundOfferTimeout || e == EndInboundOfferInvalidAnswer || e == EndEdgeRestart
		if (got == ws.StopSystemShutdown) != drain && !noSocket {
			t.Errorf("%s: stop reason %q", e, got)
		}
		if le, ok := localEnds[e]; ok && le.stop != got {
			t.Errorf("%s: applyLocal sends %q, decideRemote %q", e, le.stop, got)
		}
	}
}
