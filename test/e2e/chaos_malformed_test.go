//go:build chaos

package e2e

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/netem"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// sipTemplates are plausible SIP messages a corrupted flood is made from.
func sipTemplates(target string, i int) []string {
	callID := fmt.Sprintf("flood-%d@127.0.0.1", i)
	base := func(method, extra string) string {
		return method + " sip:+918000999" + strconv.Itoa(i%1000) + "@" + target + " SIP/2.0\r\n" +
			"Via: SIP/2.0/UDP 127.0.0.1:5999;branch=z9hG4bK" + strconv.Itoa(i) + "\r\n" +
			"Max-Forwards: 70\r\nFrom: <sip:flood@127.0.0.1>;tag=f" + strconv.Itoa(i) + "\r\n" +
			"To: <sip:+918000999@" + target + ">\r\nCall-ID: " + callID + "\r\n" +
			"CSeq: " + strconv.Itoa(i) + " " + method + "\r\nContact: <sip:flood@127.0.0.1:5999>\r\n" + extra
	}
	sdp := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 4000 RTP/AVP 8\r\n"
	return []string{
		base("INVITE", "Content-Type: application/sdp\r\nContent-Length: "+strconv.Itoa(len(sdp))+"\r\n\r\n"+sdp),
		base("BYE", "Content-Length: 0\r\n\r\n"),
		base("OPTIONS", "Content-Length: 0\r\n\r\n"),
		base("INVITE", "Content-Length: 99999999\r\n\r\nshort"),
		base("INVITE", "Content-Length: -5\r\n\r\n"),
		base("REGISTER", "Expires: -1\r\nContent-Length: 0\r\n\r\n"),
		"SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP " + target + ";branch=z9hG4bKnope\r\nCall-ID: " + callID + "\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n",
		"\x00\x01\x02 not sip at all \xff\xfe",
		"INVITE",
		"",
	}
}

// edgeRTPPort returns the edge's RTP port from the SDP the trunk received.
func edgeRTPPort(t testing.TB, sdp string) int {
	t.Helper()
	m := regexp.MustCompile(`m=audio (\d+) `).FindStringSubmatch(sdp)
	if m == nil {
		t.Fatalf("no m=audio in %q", sdp)
	}
	p, _ := strconv.Atoi(m[1])
	return p
}

// TestChaosMalformedFlood floods the edge, from an allowed trunk source, with corrupted
// and malformed SIP (bit flips, truncation, absurd Content-Length, binary garbage, stray
// responses) and its live calls' RTP ports with corrupted, truncated and foreign packets,
// at a high rate. The edge must not panic (a panic kills the test binary), the attacked
// call must keep its media rate, other calls must set up and end normally during the flood,
// and nothing may leak.
func TestChaosMalformedFlood(t *testing.T) {
	t.Parallel()
	s := seed(t, 200)
	e := newEdge(t, edgeConfig{noRTP: 10 * time.Second, dialTimeout: 4 * time.Second})
	tr := newChaosTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true}, nil, nil, nil)
	e.putTrunk(e.agencyCtl, "flood", trunkSpec(tr.Trunk, "udp"))
	edgeSIP := e.app.SIPAddr(sip.UDP)

	// A victim call whose RTP port is flooded, also through its own (latched) source.
	tr.SetScript("+919873000001", answered(50*time.Millisecond, 0))
	victim := mustDial(t, e.agencyCtl, dialReq(e.agency, "flood", "+919873000001", "victim"))
	vs, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "victim")
	if err != nil {
		t.Fatal(err)
	}
	leg := waitCall(t, tr.Trunk, "+919873000001")
	if _, err := vs.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
		t.Fatal(err)
	}
	edgeRTP := netip.AddrPortFrom(loopback, uint16(edgeRTPPort(t, leg.State().RemoteSDP)))

	// The flooders: SIP from the trunk's IP (an allowed source) on another port, RTP from
	// the trunk's IP on another port (trusted IP, unlatched), and corrupted copies of the
	// trunk's real RTP on the latched socket.
	sipSock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sipSock.Close() }()
	rtpSock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtpSock.Close() }()
	tr.RTP(leg.ID).Out().Set(netem.Impairment{Corrupt: 0.3, CorruptBits: 8, Truncate: 0.1, Duplicate: 0.3})
	latched := tr.RTP(leg.ID)

	corrupt := netem.NewLink(s, netem.Impairment{Corrupt: 0.5, CorruptBits: 4, Truncate: 0.2})
	rng, rng2 := rand.New(rand.NewPCG(s, 1)), rand.New(rand.NewPCG(s, 2))
	ctx, stop := context.WithCancel(context.Background())
	var sent atomic.Int64
	var wg sync.WaitGroup
	const rate = 2000 // packets per second per flooder
	wg.Go(func() {
		tick := time.NewTicker(time.Second / rate * 10)
		defer tick.Stop()
		for i := 0; ctx.Err() == nil; i++ {
			<-tick.C
			for j := range 10 {
				tpl := sipTemplates(edgeSIP.String(), i*10+j)
				for _, d := range corrupt.Process([]byte(tpl[rng.IntN(len(tpl))]), time.Now()) {
					_, _ = sipSock.WriteToUDPAddrPort(d.Data, edgeSIP)
					sent.Add(1)
				}
			}
		}
	})
	wg.Go(func() {
		tick := time.NewTicker(time.Second / rate * 10)
		defer tick.Stop()
		buf := make([]byte, 400)
		for ctx.Err() == nil {
			<-tick.C
			for range 10 {
				n := rng2.IntN(len(buf))
				for k := range n {
					buf[k] = byte(rng2.Uint32())
				}
				if n > 0 && rng2.IntN(2) == 0 {
					buf[0] = 0x80 // looks like RTP v2
				}
				_, _ = rtpSock.WriteToUDPAddrPort(buf[:n], edgeRTP)
				_, _ = latched.WriteTo(buf[:n], net.UDPAddrFromAddrPort(edgeRTP))
				sent.Add(2)
			}
		}
	})

	// Calls during the flood set up, carry media and end normally.
	time.Sleep(500 * time.Millisecond)
	floodStart := time.Now()
	var calls []string
	for i := range 4 {
		n := fmt.Sprintf("+9198731000%02d", i)
		tr.SetScript(n, answered(50*time.Millisecond, 2*time.Second))
		c := mustDial(t, e.agencyCtl, dialReq(e.agency, "flood", n, n))
		calls = append(calls, c.Id)
	}
	for _, id := range calls {
		if ev := requireOneEnding(t, e.agency, id, 30*time.Second); ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			t.Errorf("call during the flood: %s", ev.Body)
		}
	}
	time.Sleep(3 * time.Second)
	stop()
	wg.Wait()
	// The flood shares the test machine's CPUs with the edge (and the race detector), so
	// allow some arrival wobble, but no frame may be lost.
	if r := mediaRate(vs, floodStart.Add(time.Second), floodStart.Add(4*time.Second)); r < 40 || r > 60 {
		t.Errorf("victim call under an RTP flood: %.1f media frames/s, want 50", r)
	}
	if g := vs.SequenceGaps(); g != 0 {
		t.Errorf("victim call under an RTP flood: %d frames lost on the way to the consumer", g)
	}
	if st := e.agency.Violations(); len(st) > 0 {
		t.Fatalf("violations %v", st)
	}
	_, _ = e.agencyCtl.Hangup(context.Background(), victim.Id)
	if ev := requireOneEnding(t, e.agency, victim.Id, 20*time.Second); ev.Status() != "completed" || ev.String("ended_by") != "local" {
		t.Errorf("victim: %s", ev.Body)
	}
	waitTrunkLegsEnded(t, tr.Trunk, 30*time.Second)
	e.waitSettled(t, 30*time.Second)
	m := e.metrics(t)
	invalid := metricValue(m, "sip_rtp_invalid_drops_total")
	foreign := metricValue(m, "sip_rtp_foreign_drops_total")
	t.Logf("sent %d junk packets; sip_rtp_invalid_drops_total %v, sip_rtp_foreign_drops_total %v", sent.Load(), invalid, foreign)
	if invalid <= 0 || foreign <= 0 {
		t.Errorf("flood not counted: invalid %v foreign %v", invalid, foreign)
	}
	// The edge still answers SIP after the flood.
	tr.SetScript("+919873200001", answered(50*time.Millisecond, 500*time.Millisecond))
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "flood", "+919873200001", "after-flood"))
	requireOneEnding(t, e.agency, c.Id, 20*time.Second)
}
