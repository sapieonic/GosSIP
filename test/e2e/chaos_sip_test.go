//go:build chaos

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/netem"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// lossySIP is 20 % loss, 10 % duplicates, 10 % reordering and 0–20 ms jitter.
func lossySIP() netem.Impairment {
	return netem.Impairment{
		Loss: 0.2, Duplicate: 0.1, Reorder: 0.1, ReorderDelay: 30 * time.Millisecond,
		Jitter: 20 * time.Millisecond,
	}
}

// outcome of one outbound call in a chaos run.
type chaosCall struct {
	kind   string
	number string
	status int    // POST /v1/calls status
	id     string // call id when 201
}

// TestChaosSIPLossy runs outbound and inbound calls over a SIP link with 20 % loss in each
// direction, duplicates and reordering. Calls must still set up through retransmissions
// (or fail cleanly with 504 not_sent when no 1xx makes it within the dial timeout), BYE and
// CANCEL (including a CANCEL crossing a 200) must complete, every call must end within its
// timers with exactly one signed, ordered ending, no trunk leg may stay up, and the edge
// must release every channel and RTP port.
func TestChaosSIPLossy(t *testing.T) {
	t.Parallel()
	s := seed(t, 1)
	e := newEdge(t, edgeConfig{dialTimeout: 4 * time.Second, noRTP: 15 * time.Second})
	tr := newChaosTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true},
		netem.NewLink(s, lossySIP()), netem.NewLink(s+1, lossySIP()), nil)
	e.putTrunk(e.agencyCtl, "lossy", trunkSpec(tr.Trunk, "udp"))

	kinds := map[string]simtrunk.Script{
		"trunk_bye": answered(100*time.Millisecond, 1500*time.Millisecond),
		"local_bye": answered(100*time.Millisecond, 0),
		"cancel_race": {Name: "cancel-race", Provisionals: []simtrunk.Provisional{{Code: 180}},
			AnswerOnCancel: true},
		"cancel": simtrunk.RingForever(),
		"busy":   simtrunk.Busy(),
	}
	order := []string{"trunk_bye", "local_bye", "cancel_race", "cancel", "busy"}
	const perKind = 6
	var (
		mu    sync.Mutex
		calls []chaosCall
		wg    sync.WaitGroup
	)
	for i := range perKind {
		for k, kind := range order {
			n := fmt.Sprintf("+9198700%02d%03d", k, i)
			tr.SetScript(n, kinds[kind])
			wg.Go(func() {
				time.Sleep(time.Duration(i*len(order)+k) * 40 * time.Millisecond)
				r := dial(t, e.agencyCtl, dialReq(e.agency, "lossy", n, n), "")
				cc := chaosCall{kind: kind, number: n, status: r.status}
				switch {
				case r.status == http.StatusCreated:
					cc.id = r.call.Id
				case r.status == http.StatusGatewayTimeout && r.err != nil && r.err.Code == "not_sent":
					// No 1xx crossed the lossy link within the dial timeout: a clean failure.
				case kind == "busy" && r.status == http.StatusBadGateway && r.err != nil && r.err.Code == "refused":
					// 100 and 180 lost, the 486 arrived: refused before any 1xx, no callbacks.
				default:
					t.Errorf("dial %s (%s): %d %s", n, kind, r.status, r.body)
				}
				mu.Lock()
				calls = append(calls, cc)
				mu.Unlock()
				if cc.id == "" {
					return
				}
				switch kind {
				case "local_bye":
					if _, err := e.agency.WaitEvent(ctxT(t, 30*time.Second), cc.id, "answer"); err != nil {
						t.Errorf("%s: no answer: %v", n, err)
						return
					}
					time.Sleep(500 * time.Millisecond)
					_, _ = e.agencyCtl.Hangup(context.Background(), cc.id)
				case "cancel_race", "cancel":
					// A 180 is sent once and not retransmitted over UDP, so it may be lost for
					// good; the consumer gives up waiting for ringing and hangs up anyway.
					_, _ = e.agency.WaitEvent(ctxT(t, 3*time.Second), cc.id, "ringing")
					_, _ = e.agencyCtl.Hangup(context.Background(), cc.id)
				}
			})
		}
	}

	// Inbound over the same lossy link: a caller BYE and a caller CANCEL during the offer.
	e.agency.SetOfferPolicyFor("lossy-in", e.agency.Stream(fakeconsumer.StreamOptions{Label: "lossy-in"}))
	e.agency.SetOfferPolicyFor("lossy-slow", fakeconsumer.Slow(3*time.Second, e.agency.Stream(fakeconsumer.StreamOptions{})))
	target := e.app.SIPAddr(sip.UDP).String()
	var inbound []string
	for i := range 6 {
		did, label := fmt.Sprintf("+91800777%04d", i), "lossy-in"
		if i%3 == 2 {
			label = "lossy-slow"
		}
		url := e.agency.OfferURLFor(label)
		if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "lossy", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID %s: %d", did, code)
		}
		inbound = append(inbound, did)
		wg.Go(func() {
			c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did, From: "+919812300000"})
			if err != nil {
				t.Errorf("dial in %s: %v", did, err)
				return
			}
			if label == "lossy-slow" {
				if _, err := c.WaitState(ctxT(t, 20*time.Second), func(s simtrunk.CallState) bool { return len(s.Provisionals) > 0 }); err != nil {
					t.Errorf("%s: no provisional: %v", did, err)
				}
				time.Sleep(500 * time.Millisecond)
				_ = c.Cancel(ctxT(t, 40*time.Second))
				return
			}
			if _, err := c.WaitState(ctxT(t, 30*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.Ended }); err != nil {
				t.Errorf("%s: not answered: %v", did, err)
				return
			}
			time.Sleep(time.Second)
			_ = c.Bye(ctxT(t, 40*time.Second), 16)
		})
	}
	wg.Wait()

	// Nothing may stay up at the carrier, and the edge must release everything.
	waitTrunkLegsEnded(t, tr.Trunk, 60*time.Second)
	e.waitSettled(t, 60*time.Second)
	notSent := 0
	for _, c := range calls {
		if c.id == "" {
			notSent++
			continue
		}
		ev := requireOneEnding(t, e.agency, c.id, 30*time.Second)
		want := map[string][]string{
			"trunk_bye":   {"completed"},
			"local_bye":   {"completed"},
			"cancel_race": {"canceled", "completed"},
			"cancel":      {"canceled"},
			"busy":        {"busy"},
		}[c.kind]
		if !contains(want, ev.Status()) {
			t.Errorf("%s (%s): hangup %s, want one of %v: %s", c.number, c.kind, ev.Status(), want, ev.Body)
		}
	}
	for _, did := range inbound {
		ev := inboundStatus(t, e.agency, did)
		if n := endings(e.agency, ev.CallID); n != 1 {
			t.Errorf("inbound %s: %d endings", did, n)
		}
	}
	if notSent > len(calls)/5 {
		t.Errorf("%d of %d dials got 504 not_sent: retransmissions are not working", notSent, len(calls))
	}
	t.Logf("%d outbound calls (%d not_sent), %d inbound; SIP to edge %+v, from edge %+v",
		len(calls), notSent, len(inbound), tr.SIPToEdge.Stats(), tr.SIPFromEdge.Stats())
	if tr.SIPToEdge.Stats().Lost == 0 || tr.SIPFromEdge.Stats().Duplicated == 0 {
		t.Error("the impairment did nothing")
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TestChaosSIPViaProxy puts a netem.Proxy between the edge and the trunk for SIP (the edge
// sees the proxy as the trunk host; the edge's Via gets rport and simtrunk sends in-dialog
// requests to their source, so everything comes back through the proxy; simtrunk's own
// address in its messages is rewritten to the proxy's, see test/netem), with
// loss and delay on both directions. Media flows directly. A full call with a remote BYE and
// one with a local BYE must complete, and nothing must leak.
func TestChaosSIPViaProxy(t *testing.T) {
	t.Parallel()
	s := seed(t, 10)
	e := newEdge(t, edgeConfig{dialTimeout: 4 * time.Second, noRTP: 15 * time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true, SendToSource: true})
	imp := netem.Impairment{Loss: 0.15, Delay: 15 * time.Millisecond, Jitter: 15 * time.Millisecond}
	toTrunk, toEdge := netem.NewLink(s, imp), netem.NewLink(s+1, imp)
	// simtrunk's own address in its messages (Contact, Via) becomes the proxy's, which is
	// only known once the proxy is bound.
	edgeSIP := e.app.SIPAddr(sip.UDP).String()
	var proxyAddr atomic.Value
	proxyAddr.Store("")
	p, err := netem.NewProxy(netem.ProxyOptions{
		Listen:     netip.AddrPortFrom(netip.MustParseAddr("127.0.0.31"), 0),
		Upstream:   tr.UDPAddr(),
		ToUpstream: toTrunk,
		ToClient:   toEdge,
		// The edge's Via asks for rport, so simtrunk answers to the proxy (its source)
		// rather than to the Via address, as a carrier behind NAT would.
		UpstreamRewrite: netem.ReplaceAll(edgeSIP+";branch=", edgeSIP+";rport;branch="),
		ClientRewrite: func(b []byte) []byte {
			return netem.ReplaceAll(tr.UDPAddr().String(), proxyAddr.Load().(string))(b)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	addr := p.Addr()
	proxyAddr.Store(addr.String())

	spec := trunkSpec(tr, "udp")
	spec.Host = addr.Addr().String()
	port := int(addr.Port())
	spec.Port = &port
	e.putTrunk(e.agencyCtl, "proxied", spec)
	tr.SetScript("+919871000001", answered(100*time.Millisecond, 1500*time.Millisecond))
	tr.SetScript("+919871000002", answered(100*time.Millisecond, 0))

	remote := mustDial(t, e.agencyCtl, dialReq(e.agency, "proxied", "+919871000001", "px-1"))
	local := mustDial(t, e.agencyCtl, dialReq(e.agency, "proxied", "+919871000002", "px-2"))
	if _, err := e.agency.WaitEvent(ctxT(t, 30*time.Second), local.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	st, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "px-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
		t.Fatalf("no media with signalling through the proxy: %v", err)
	}
	_, _ = e.agencyCtl.Hangup(context.Background(), local.Id)
	if ev := requireOneEnding(t, e.agency, remote.Id, 40*time.Second); ev.Status() != "completed" || ev.String("ended_by") != "remote" {
		t.Errorf("remote BYE call: %s", ev.Body)
	}
	if ev := requireOneEnding(t, e.agency, local.Id, 40*time.Second); ev.Status() != "completed" || ev.String("ended_by") != "local" {
		t.Errorf("local BYE call: %s", ev.Body)
	}
	waitTrunkLegsEnded(t, tr, 40*time.Second)
	e.waitSettled(t, 30*time.Second)
	// The edge's in-dialog requests (ACK, BYE) went through the proxy, not around it.
	bye, err := waitCall(t, tr, "+919871000002").WaitMessage(ctxT(t, time.Second), simtrunk.Received("BYE"))
	if err != nil {
		t.Fatal(err)
	}
	if src, _ := p.UpstreamSource(e.app.SIPAddr(sip.UDP)); bye.Remote != src.String() {
		t.Errorf("BYE came from %s, want the proxy's upstream socket %s", bye.Remote, src)
	}
	if p.Sessions() != 1 {
		t.Errorf("proxy saw %d clients, want the edge's one SIP socket", p.Sessions())
	}
	t.Logf("to trunk %+v, to edge %+v", toTrunk.Stats(), toEdge.Stats())
}
