package dialog

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// fakeNet is a network without sockets: requests fail to send, writes are
// dropped. Handlers are kept so the test can call the layer's serve.
type fakeNet struct {
	mu      sync.Mutex
	written []*siplib.Request
}

var errNoNetwork = errors.New("fake: no network")

func (*fakeNet) request(context.Context, sip.Transport, *siplib.Request) (siplib.ClientTransaction, error) {
	return nil, errNoNetwork
}

func (n *fakeNet) write(_ sip.Transport, req *siplib.Request) error {
	n.mu.Lock()
	n.written = append(n.written, req)
	n.mu.Unlock()
	return nil
}

func (*fakeNet) contact(sip.Transport, string) *siplib.ContactHeader {
	return &siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: "gossip", Host: extIP.String(), Port: 5060}}
}

func (*fakeNet) advertised(sip.Transport) netip.AddrPort { return netip.AddrPortFrom(extIP, 5060) }

func (*fakeNet) connAlive(sip.Transport, netip.AddrPort) bool { return true }

func (*fakeNet) handle(siplib.RequestMethod, sip.Handler) error { return nil }

func (*fakeNet) onUnhandledResponse(func(*siplib.Response)) {}

// fakeServerTx records the response written to it.
type fakeServerTx struct {
	mu   sync.Mutex
	res  []*siplib.Response
	done chan struct{}
}

func newFakeServerTx() *fakeServerTx { return &fakeServerTx{done: make(chan struct{})} }

func (tx *fakeServerTx) Respond(res *siplib.Response) error {
	tx.mu.Lock()
	tx.res = append(tx.res, res)
	tx.mu.Unlock()
	return nil
}

func (tx *fakeServerTx) responses() []*siplib.Response {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return append([]*siplib.Response(nil), tx.res...)
}

func (*fakeServerTx) Acks() <-chan *siplib.Request          { return nil }
func (*fakeServerTx) OnCancel(siplib.FnTxCancel) bool       { return true }
func (*fakeServerTx) Terminate()                            {}
func (*fakeServerTx) OnTerminate(siplib.FnTxTerminate) bool { return true }
func (tx *fakeServerTx) Done() <-chan struct{}              { return tx.done }
func (*fakeServerTx) Err() error                            { return nil }

const (
	fuzzCallID   = "fuzz-call"
	fuzzLocalTag = "ourtag"
	fuzzPeerTag  = "t1"
)

// confirmedLayer returns a layer over fakeNet with one confirmed outbound
// dialog (Call-ID fuzz-call, tags ourtag/t1), as if a 2xx had been ACKed.
func confirmedLayer(tb testing.TB) (*Layer, *dialog) {
	tb.Helper()
	l, err := newLayer(&fakeNet{}, Config{Logger: testLogger(), Clock: newFakeClock()})
	if err != nil {
		tb.Fatal(err)
	}
	p := params()
	p.CallID = fuzzCallID
	d, err := l.newOutbound(Target{Host: "carrier.example", Addrs: []netip.Addr{loopback}, Transport: sip.UDP}, p)
	if err != nil {
		tb.Fatal(err)
	}
	d.key.localTag = fuzzLocalTag
	ans, _, err := sdp.Answer(d.payload.offer, peerRTP, nil)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := d.media.ApplyAnswer(ans); err != nil {
		tb.Fatal(err)
	}
	d.leg = &leg{tag: fuzzPeerTag, target: siplib.Uri{Scheme: "sip", Host: "127.0.0.1", Port: 5070}, dest: netip.MustParseAddrPort("127.0.0.1:5070")}
	d.confirmed = true
	d.uac.final = true
	d.uac.invite = d.buildInvite(d.uac.seq, d.payload, nil)
	if err := l.register(d); err != nil {
		tb.Fatal(err)
	}
	go d.run()
	return l, d
}

func fuzzRequest(method, cseqMethod string, cseq int, extra, body string) string {
	var b strings.Builder
	b.WriteString(method + " sip:gossip@203.0.113.10:5060 SIP/2.0\r\n")
	b.WriteString("Via: SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bK-fuzz1\r\n")
	b.WriteString("From: <sip:+919812345678@carrier.example>;tag=" + fuzzPeerTag + "\r\n")
	b.WriteString("To: <sip:+918000000000@203.0.113.10>;tag=" + fuzzLocalTag + "\r\n")
	b.WriteString("Call-ID: " + fuzzCallID + "\r\n")
	b.WriteString("CSeq: " + itoa(uint32(cseq)) + " " + cseqMethod + "\r\n")
	b.WriteString("Max-Forwards: 70\r\n")
	b.WriteString("Contact: <sip:trunk@127.0.0.1:5070>\r\n")
	b.WriteString(extra)
	if body != "" {
		b.WriteString("Content-Type: application/sdp\r\n")
	}
	b.WriteString("Content-Length: " + itoa(uint32(len(body))) + "\r\n\r\n" + body)
	return b.String()
}

const fuzzOffer = "v=0\r\no=trunk 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
	"m=audio 20000 RTP/AVP 8 101\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:101 telephone-event/8000\r\na=sendonly\r\n"

// allowedStatus are the only responses the layer may give to a request
// from the trunk.
var allowedStatus = map[int]bool{200: true, 400: true, 405: true, 415: true, 422: true, 480: true, 481: true, 488: true, 491: true, 500: true}

// FuzzInDialogRequest feeds malformed in-dialog requests through the
// layer's handler into a confirmed dialog: it must never panic, never hang,
// and answer every request with 2xx or one of the expected 4xx/5xx.
func FuzzInDialogRequest(f *testing.F) {
	seeds := []string{
		fuzzRequest("BYE", "BYE", 5, "Reason: Q.850;cause=16;text=\"Normal\"\r\n", ""),
		fuzzRequest("INVITE", "INVITE", 6, "Session-Expires: 1800;refresher=uac\r\n", fuzzOffer),
		fuzzRequest("INVITE", "INVITE", 7, "", ""),
		fuzzRequest("INVITE", "INVITE", 8, "", g729Offer),
		fuzzRequest("UPDATE", "UPDATE", 9, "Session-Expires: 30\r\n", ""),
		fuzzRequest("UPDATE", "UPDATE", 10, "Session-Expires: x;refresher=bad\r\n", fuzzOffer),
		fuzzRequest("INFO", "INFO", 11, "", ""),
		fuzzRequest("PRACK", "PRACK", 12, "RAck: 1 2 INVITE\r\n", ""),
		fuzzRequest("ACK", "ACK", 13, "", fuzzOffer),
		fuzzRequest("INVITE", "INVITE", 14, "", "v=0\r\nm=audio x\r\n"),
		fuzzRequest("MESSAGE", "MESSAGE", 15, "", ""),
		fuzzRequest("BYE", "INVITE", 16, "", ""),
		fuzzRequest("CANCEL", "CANCEL", 17, "", ""),
		strings.Replace(fuzzRequest("BYE", "BYE", 18, "", ""), "Call-ID: fuzz-call\r\n", "", 1),
		strings.Replace(fuzzRequest("BYE", "BYE", 19, "", ""), ";tag=t1", "", 1),
		strings.Replace(fuzzRequest("INVITE", "INVITE", 20, "", ""), ";tag=ourtag", "", 1),
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := sip.ParseMessage(b)
		if err != nil {
			return
		}
		req, ok := m.(*siplib.Request)
		if !ok {
			return
		}
		l, _ := confirmedLayer(t)
		defer l.Close()
		tx := newFakeServerTx()
		l.serve(req, tx)
		res := tx.responses()
		if req.IsAck() {
			if len(res) != 0 {
				t.Fatalf("ACK answered %d", res[0].StatusCode)
			}
			return
		}
		if len(res) != 1 {
			t.Fatalf("%d responses to %q", len(res), req.Method)
		}
		code := res[0].StatusCode
		if !allowedStatus[code] {
			t.Fatalf("%s answered %d", req.Method, code)
		}
		if req.CallID() == nil || req.From() == nil || req.To() == nil || req.CSeq() == nil {
			if code != 400 {
				t.Fatalf("request without mandatory headers answered %d", code)
			}
		}
		if req.Method == siplib.INVITE && code == 200 && len(res[0].Body()) == 0 {
			t.Fatal("2xx to a re-INVITE without SDP")
		}
	})
}

// The seeds as a table: the expected answer to each.
func TestInDialogRequestTable(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		code int
	}{
		{"BYE", fuzzRequest("BYE", "BYE", 5, "", ""), 200},
		{"re-INVITE hold", fuzzRequest("INVITE", "INVITE", 6, "", fuzzOffer), 200},
		{"offerless re-INVITE", fuzzRequest("INVITE", "INVITE", 7, "", ""), 200},
		{"G.729 only", fuzzRequest("INVITE", "INVITE", 8, "", g729Offer), 488},
		{"malformed SDP", fuzzRequest("INVITE", "INVITE", 14, "", "v=0\r\nm=audio x\r\n"), 400},
		{"Session-Expires too small", fuzzRequest("UPDATE", "UPDATE", 9, "Session-Expires: 30\r\n", ""), 422},
		{"bad Session-Expires", fuzzRequest("UPDATE", "UPDATE", 10, "Session-Expires: x;refresher=bad\r\n", ""), 400},
		{"INFO", fuzzRequest("INFO", "INFO", 11, "", ""), 200},
		{"PRACK", fuzzRequest("PRACK", "PRACK", 12, "", ""), 481},
		{"MESSAGE", fuzzRequest("MESSAGE", "MESSAGE", 15, "", ""), 405},
		{"CSeq method mismatch", fuzzRequest("BYE", "INVITE", 16, "", ""), 400},
		{"CANCEL without transaction", fuzzRequest("CANCEL", "CANCEL", 17, "", ""), 481},
		{"no Call-ID", strings.Replace(fuzzRequest("BYE", "BYE", 18, "", ""), "Call-ID: fuzz-call\r\n", "", 1), 400},
		{"no remote tag", strings.Replace(fuzzRequest("BYE", "BYE", 19, "", ""), ";tag=t1", "", 1), 481},
		{"no local tag: a new call", strings.Replace(fuzzRequest("INVITE", "INVITE", 20, "", ""), ";tag=ourtag", "", 1), 480},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := sip.ParseMessage([]byte(tt.raw))
			if err != nil {
				t.Fatal(err)
			}
			l, _ := confirmedLayer(t)
			defer l.Close()
			tx := newFakeServerTx()
			l.serve(m.(*siplib.Request), tx)
			res := tx.responses()
			if len(res) != 1 || res[0].StatusCode != tt.code {
				codes := []int{}
				for _, r := range res {
					codes = append(codes, r.StatusCode)
				}
				t.Fatalf("answered %v, want %d", codes, tt.code)
			}
		})
	}
}
