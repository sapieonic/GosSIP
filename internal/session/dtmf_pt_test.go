package session

import (
	"testing"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// The trunk's answer renumbered telephone-event: the stream accepts DTMF
// under the answer's number and under our offer's.
func TestDTMFPayloadTypesFromAnswer(t *testing.T) {
	r := newRig(t)
	id, d := r.connect(baseReq())
	ev := answered(sdp.PCMA, false)
	ev.Negotiated.DTMFPT, ev.Negotiated.OfferedDTMFPT = 96, sdp.DefaultDTMFPT
	d.push(ev)
	r.waitBridge()
	rem := r.alloc.last().remoteList()
	if len(rem) != 1 || rem[0].DTMFPT != 96 || rem[0].AltDTMFPT != sdp.DefaultDTMFPT {
		t.Fatalf("remote %+v", rem)
	}
	d.push(dialog.RemoteBye{})
	r.waitEnded(id)
	r.checkReleased()
}
