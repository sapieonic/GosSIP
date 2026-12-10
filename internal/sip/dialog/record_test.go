package dialog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

var restartReason = sip.Q850Reason(41, "edge_restart")

// roundTrip passes r through its JSON form, as the journal stores it.
func roundTrip(t *testing.T, r Record) Record {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var out Record
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return out
}

func byeCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	t.Cleanup(cancel)
	return ctx
}

// TestByeFromRecordOutbound answers a call, lets the layer that holds it die
// without a BYE, and ends the trunk's leg from the Answered Record with a
// second layer on another port, as a restarted edge does: same Call-ID and
// tags, Request-URI from the trunk's Contact, the route set, a CSeq above
// everything the first layer could have used, and the Reason.
func TestByeFromRecordOutbound(t *testing.T) {
	t.Parallel()
	for _, tr := range []sip.Transport{sip.UDP, sip.TCP} {
		t.Run(string(tr), func(t *testing.T) {
			t.Parallel()
			e1 := newEnv(t, nil)
			p := newPeer(t, e1, tr)
			rr := siplib.NewHeader("Record-Route", fmt.Sprintf("<sip:%s;lr>", p.addr))
			_, ic, a := answered(t, e1, p, rr)
			rec := a.Record
			if !rec.Valid() {
				t.Fatalf("Record not valid: %+v", rec)
			}
			if rec.CallID != ic.req.CallID().Value() || rec.RemoteTag != ic.tag || rec.LocalTag != fromTag(ic.req) ||
				rec.Transport != tr || rec.Dest != p.addr || len(rec.RouteSet) != 1 {
				t.Fatalf("Record = %+v", rec)
			}
			if rec.CSeq < ic.req.CSeq().SeqNo+CSeqReserve {
				t.Fatalf("Record CSeq %d, INVITE CSeq %d", rec.CSeq, ic.req.CSeq().SeqNo)
			}
			rec = roundTrip(t, rec)
			e1.layer.Close() // the "crash": no BYE leaves

			e2 := newEnv(t, nil)
			if err := e2.layer.ByeFromRecord(byeCtx(t), rec, restartReason); err != nil {
				t.Fatalf("ByeFromRecord: %v", err)
			}
			bye := p.nextReq(siplib.BYE)
			if bye.CallID().Value() != rec.CallID || fromTag(bye) != rec.LocalTag || toTag(bye) != ic.tag {
				t.Errorf("BYE dialog ids: %s", bye.String())
			}
			if bye.CSeq().SeqNo != rec.CSeq {
				t.Errorf("BYE CSeq %d, want %d", bye.CSeq().SeqNo, rec.CSeq)
			}
			if bye.Recipient.User != "trunk" || bye.Recipient.Port != int(p.addr.Port()) {
				t.Errorf("BYE Request-URI %s, want the trunk's Contact", bye.Recipient.String())
			}
			if got := header(bye, "Route"); got != fmt.Sprintf("<sip:%s;lr>", p.addr) {
				t.Errorf("Route %q", got)
			}
			if got := header(bye, "Reason"); got != `Q.850;cause=41;text="edge_restart"` {
				t.Errorf("Reason %q", got)
			}
			if bye.From().Address.User != "+918000000000" || bye.To().Address.User != "+919812345678" {
				t.Errorf("From/To: %s / %s", bye.From().Value(), bye.To().Value())
			}
			if via := bye.Via(); via == nil || via.Port != int(e2.stack.LocalAddr(tr).Port()) {
				t.Errorf("Via %v: not the new layer's", via)
			}
			if e2.layer.Len() != 0 {
				t.Errorf("the recovered dialog entered the routing table")
			}
		})
	}
}

// TestByeFromRecordInbound does the same for an inbound call: our From is
// the caller's To, the BYE goes to the caller's Contact at its source.
func TestByeFromRecordInbound(t *testing.T) {
	t.Parallel()
	e1, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e1)
	inv, in := incoming(t, r, ch, callerOffer())
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	ok := r.expectStatus(200)
	r.send(r.callerRequest(inv, ok, siplib.ACK, 1, nil))
	a := expect[Answered](t, in)
	rec := roundTrip(t, a.Record)
	if !rec.Valid() || rec.RemoteTag != "caller" || rec.LocalTag != in.LocalTag() || rec.Dest != r.addr() ||
		rec.Transport != sip.UDP || rec.Redial.IsValid() {
		t.Fatalf("Record = %+v", rec)
	}
	e1.layer.Close()

	e2 := newEnv(t, nil)
	errc := make(chan error, 1)
	go func() { errc <- e2.layer.ByeFromRecord(byeCtx(t), rec, restartReason) }()
	bye := r.next(siplib.BYE)
	if fromTag(bye) != in.LocalTag() || toTag(bye) != "caller" || bye.CallID().Value() != inv.CallID().Value() {
		t.Errorf("BYE ids: %s", bye.String())
	}
	if bye.From().Address.User != "08000000001" || bye.To().Address.User != "+919800000000" {
		t.Errorf("BYE From/To: %s / %s", bye.From().Value(), bye.To().Value())
	}
	if bye.Recipient.User != "trunk" || bye.Recipient.Port != int(r.addr().Port()) {
		t.Errorf("BYE Request-URI %s", bye.Recipient.String())
	}
	r.to = e2.stack.LocalAddr(sip.UDP)
	r.send(siplib.NewResponseFromRequest(bye, 200, "OK", nil))
	if err := <-errc; err != nil {
		t.Fatalf("ByeFromRecord: %v", err)
	}
}

func TestByeFromRecordErrors(t *testing.T) {
	t.Parallel()
	e1 := newEnv(t, nil)
	p := newPeer(t, e1, sip.UDP)
	_, _, a := answered(t, e1, p)
	rec := a.Record
	e1.layer.Close()
	e2 := newEnv(t, nil)

	t.Run("481", func(t *testing.T) {
		p.on(siplib.BYE, func(req *siplib.Request) *siplib.Response {
			return siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil)
		})
		err := e2.layer.ByeFromRecord(byeCtx(t), rec, restartReason)
		var be *ByeError
		if !errors.As(err, &be) || be.Code != 481 {
			t.Fatalf("err = %v, want ByeError 481", err)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback.AsSlice()})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		silent := rec
		silent.Dest = c.LocalAddr().(*net.UDPAddr).AddrPort()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := e2.layer.ByeFromRecord(ctx, silent, restartReason); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want deadline", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("ByeFromRecord ignored its context")
		}
	})
	t.Run("invalid", func(t *testing.T) {
		for name, mod := range map[string]func(*Record){
			"no tag":      func(r *Record) { r.RemoteTag = "" },
			"no dest":     func(r *Record) { r.Dest = netip.AddrPort{} },
			"unspecified": func(r *Record) { r.Dest = netip.MustParseAddrPort("0.0.0.0:5060") },
			"transport":   func(r *Record) { r.Transport = "SCTP" },
			"bad uri":     func(r *Record) { r.RemoteTarget = "sip:" },
			"bad route":   func(r *Record) { r.RouteSet = []string{"<>"} },
		} {
			bad := rec
			mod(&bad)
			if err := e2.layer.ByeFromRecord(byeCtx(t), bad, restartReason); !errors.Is(err, ErrInvalidRecord) {
				t.Errorf("%s: err = %v, want ErrInvalidRecord", name, err)
			}
		}
	})
	t.Run("closed", func(t *testing.T) {
		e3 := newEnv(t, nil)
		e3.layer.Close()
		if err := e3.layer.ByeFromRecord(byeCtx(t), rec, restartReason); !errors.Is(err, ErrClosed) {
			t.Fatalf("err = %v, want ErrClosed", err)
		}
	})
}

// TestByeFromRecordBeforeAck: the caller's dialog is up from our 200, so the record is
// there at Accept, before any ACK. The edge "crashes" between our 200 and the ACK (the
// layer is closed, the ACK never comes) and a new layer ends the leg from that record,
// as the journal's recovery would.
func TestByeFromRecordBeforeAck(t *testing.T) {
	t.Parallel()
	e1, ch := inboundEnv(t, nil)
	r := newRawPeer(t, e1)
	inv, in := incoming(t, r, ch, callerOffer())
	if in.Record().Valid() {
		t.Fatal("Record before Accept")
	}
	if _, err := in.Accept(ourSession(), nil); err != nil {
		t.Fatal(err)
	}
	r.expectStatus(200)
	rec := roundTrip(t, in.Record())
	if !rec.Valid() || rec.RemoteTag != "caller" || rec.LocalTag != in.LocalTag() || rec.Dest != r.addr() {
		t.Fatalf("Record at the 200 = %+v", rec)
	}
	e1.layer.Close() // the crash: no ACK is processed

	e2 := newEnv(t, nil)
	errc := make(chan error, 1)
	go func() { errc <- e2.layer.ByeFromRecord(byeCtx(t), rec, restartReason) }()
	var bye *siplib.Request
	for bye == nil { // skip a retransmission of our 200 that left before the crash
		switch m := r.recv(waitTimeout).(type) {
		case *siplib.Request:
			if m.Method != siplib.BYE {
				t.Fatalf("got %s, want BYE", short(m))
			}
			bye = m
		case nil:
			t.Fatal("no BYE")
		}
	}
	if fromTag(bye) != in.LocalTag() || toTag(bye) != "caller" || bye.CallID().Value() != inv.CallID().Value() {
		t.Errorf("BYE ids: %s", bye.String())
	}
	r.to = e2.stack.LocalAddr(sip.UDP)
	r.send(siplib.NewResponseFromRequest(bye, 200, "OK", nil))
	if err := <-errc; err != nil {
		t.Fatalf("ByeFromRecord: %v", err)
	}
}
