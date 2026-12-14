package session

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry/spancheck"
)

var (
	sevenDigits = regexp.MustCompile(`[0-9]{7,}`)
	dottedQuad  = regexp.MustCompile(`[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}`)
)

// An inbound Call-ID is chosen by the trunk; carriers build it from the calling number
// or their own address, with or without an '@'. No part of it reaches the span: the
// sip_call_id attribute of an inbound call holds no number, no address and none of the
// trunk's text (ADR 0040), and the shared check no longer exempts it from the digit rule.
func TestInboundSpanCallIDCarriesNoTrunkText(t *testing.T) {
	for _, callID := range []string{
		"+447700900123-1702450000@carrier.example",
		"447700900123_88@carrier.example",
		"10.20.30.40-5060-a1b2c3",
		"198.51.100.7_5060_abc@x",
		"plainword@198.51.100.7",
	} {
		rec := tracetest.NewSpanRecorder()
		r := newInRig(t, withTracing(rec))
		d := newFakeInDialog()
		d.info.CallID = callID
		tgt, _ := r.trunks.Target(core.TrunkKey{Consumer: agency, ID: trunkID})
		r.m.AcceptInbound(d, InboundRoute{DID: testDID(""), Trunk: tgt, To: testDID("").Number, From: "anonymous"})
		var oc *offerCall
		select {
		case oc = <-r.offers.calls:
		case <-time.After(5 * time.Second):
			t.Fatal("no offer")
		}
		d.push(dialog.Canceled{Code: 487, ByCaller: true})
		v := r.waitEnded(oc.ev.CallID)
		if v.SIPCallID != callID {
			t.Errorf("call view sip_call_id %q, want the full %q", v.SIPCallID, callID)
		}
		spans := rec.Ended()
		spancheck.NoPersonalData(t, spans, attrCallID, attrStreamID)
		local, _, _ := strings.Cut(callID, "@")
		for _, s := range spans {
			for _, kv := range s.Attributes() {
				if kv.Key != attrSIPCallID {
					continue
				}
				got := kv.Value.AsString()
				if sevenDigits.MatchString(got) || dottedQuad.MatchString(got) || spancheck.HasIP(got) ||
					(len(local) >= 4 && strings.Contains(got, local[:4])) {
					t.Errorf("%s: sip_call_id %q carries trunk text of Call-ID %q", s.Name(), got, callID)
				}
			}
		}
	}
}
