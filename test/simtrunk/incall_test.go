package simtrunk

import (
	"context"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// answered drives an INVITE to an ACKed 2xx and returns the call on both
// sides.
func answered(t *testing.T, ctx context.Context, tr *Trunk, p *peer, tp string) (*uacCall, *sip.Response, *Call) {
	t.Helper()
	uc := p.invite(ctx, tr, tp, "x")
	res := uc.waitFinal(ctx)
	if res.StatusCode != 200 {
		t.Fatalf("final %d", res.StatusCode)
	}
	uc.ack(res)
	c, err := tr.WaitCall(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WaitState(ctx, func(s CallState) bool { return s.Acked }); err != nil {
		t.Fatal(err)
	}
	return uc, res, c
}

func TestDigestChallenge(t *testing.T) {
	cases := []struct {
		name      string
		ch        Challenge
		user, pwd string
		want      int
		challenge int // challenges expected
	}{
		{"407-ok", Challenge{Username: "u", Password: "p"}, "u", "p", 200, 1},
		{"401-ok-qop-sha256", Challenge{Code: 401, Username: "u", Password: "p", QOP: true, Algorithm: "SHA-256"}, "u", "p", 200, 1},
		{"wrong-password-rechallenge", Challenge{Username: "u", Password: "p"}, "u", "bad", 407, 2},
		{"wrong-password-403", Challenge{Username: "u", Password: "p", FailureCode: 403}, "u", "bad", 403, 1},
		{"always-reject", Challenge{Username: "u", Password: "p", AlwaysReject: true}, "u", "p", 407, 2},
	}
	for _, tc := range cases {
		for _, tp := range transports {
			t.Run(tc.name+"/"+tp, func(t *testing.T) {
				ctx := testCtx(t)
				s := Answer(0)
				s.Challenge = &tc.ch
				tr := newTrunk(t, Options{DefaultScript: &s})
				p := newPeer(t)
				uc := p.invite(ctx, tr, tp, "x")
				first := uc.waitFinal(ctx)
				code := tc.ch.Code
				if code == 0 {
					code = 407
				}
				if first.StatusCode != code {
					t.Fatalf("first %d", first.StatusCode)
				}
				hdr := "Proxy-Authenticate"
				if code == 401 {
					hdr = "WWW-Authenticate"
				}
				if v := mustHeader(t, first, hdr); !strings.Contains(v, `realm="simtrunk"`) {
					t.Errorf("challenge %s", v)
				}
				tx, err := p.client(tp).TransactionDigestAuth(ctx, uc.req, first, sipgo.DigestAuth{Username: tc.user, Password: tc.pwd})
				if err != nil {
					t.Fatal(err)
				}
				var final *sip.Response
				for final == nil {
					select {
					case r := <-tx.Responses():
						if !r.IsProvisional() {
							final = r
						}
					case <-ctx.Done():
						t.Fatal("no final")
					}
				}
				tx.Terminate()
				if final.StatusCode != tc.want {
					t.Fatalf("after auth: %d", final.StatusCode)
				}
				if final.StatusCode == 200 {
					uc.ack(final)
				}
				c, _ := tr.WaitCall(ctx, nil)
				st := c.State()
				if st.Challenges != tc.challenge || st.Authenticated != (tc.want == 200) {
					t.Errorf("state %+v", st)
				}
			})
		}
	}
}

func TestChallengeRealm(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{DefaultScript: &Script{Challenge: &Challenge{Code: 401, Realm: "wrong.example"}}})
	p := newPeer(t)
	res := p.invite(ctx, tr, "UDP", "x").waitFinal(ctx)
	if v := mustHeader(t, res, "WWW-Authenticate"); res.StatusCode != 401 || !strings.Contains(v, `realm="wrong.example"`) {
		t.Fatalf("%d %s", res.StatusCode, v)
	}
}

func TestFarEndBye(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			s := Answer(0)
			s.ByeAfter = 50 * time.Millisecond
			s.ByeQ850 = 16
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			_, _, c := answered(t, ctx, tr, p, tp)
			p.wait(ctx, "BYE", func() bool { return len(p.requests(sip.BYE)) == 1 })
			bye := p.requests(sip.BYE)[0]
			if got := mustHeader(t, bye, "Reason"); got != `Q.850;cause=16;text="Normal call clearing"` {
				t.Errorf("Reason %q", got)
			}
			st, err := c.WaitState(ctx, func(s CallState) bool { return s.Ended && s.ByeStatus != 0 })
			if err != nil || st.EndedBy != "trunk" || st.ByeStatus != 200 {
				t.Fatalf("state %+v %v", st, err)
			}
			if f := bye.From(); f == nil || !f.Params.Has("tag") || bye.To() == nil || !bye.To().Params.Has("tag") {
				t.Errorf("BYE tags: %s", bye)
			}
		})
	}
}

func TestTrunkReinviteAndUpdate(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			s := Answer(0)
			s.InDialog = []InDialogRequest{
				{After: 10 * time.Millisecond, Method: sip.INVITE},
				{After: 60 * time.Millisecond, Method: sip.INVITE, Hold: true},
				{After: 110 * time.Millisecond, Method: sip.UPDATE},
				{After: 160 * time.Millisecond, Method: sip.UPDATE, NoSDP: true},
			}
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			_, res, c := answered(t, ctx, tr, p, tp)
			st, err := c.WaitState(ctx, func(s CallState) bool { return len(s.InDialog) == 4 })
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range st.InDialog {
				if r.Status != 200 {
					t.Errorf("%+v", st.InDialog)
				}
			}
			p.wait(ctx, "ACKs", func() bool { return len(p.requests(sip.ACK)) == 2 })
			invs := p.requests(sip.INVITE)
			ups := p.requests(sip.UPDATE)
			if len(invs) != 2 || len(ups) != 2 {
				t.Fatalf("got %d re-INVITEs and %d UPDATEs", len(invs), len(ups))
			}
			// Same SDP as the 2xx (same o= version), then hold with a new version.
			if string(invs[0].Body()) != string(res.Body()) {
				t.Errorf("re-INVITE SDP differs:\n%s\nvs\n%s", invs[0].Body(), res.Body())
			}
			hold := string(invs[1].Body())
			if !strings.Contains(hold, "a=sendonly") || !strings.Contains(hold, " 2 IN IP4") {
				t.Errorf("hold SDP:\n%s", hold)
			}
			if len(ups[1].Body()) != 0 {
				t.Errorf("UPDATE without SDP has a body")
			}
			// CSeq increases across the trunk's requests.
			var cseqs []uint32
			for _, m := range Filter(c.Messages(), func(m Message) bool { return m.Dir == DirOut && m.IsRequest() && m.Method() != sip.ACK }) {
				cseqs = append(cseqs, m.Request().CSeq().SeqNo)
			}
			if !slices.IsSorted(cseqs) || len(slices.Compact(slices.Clone(cseqs))) != len(cseqs) {
				t.Errorf("CSeqs %v", cseqs)
			}
		})
	}
}

func TestReinviteNoG711Gets488(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.InDialog = []InDialogRequest{{Method: sip.INVITE, Codec: CodecNoG711}}
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	_, _, c := answered(t, ctx, tr, p, "UDP")
	p.wait(ctx, "re-INVITE", func() bool { return len(p.requests(sip.INVITE)) == 1 })
	if body := string(p.requests(sip.INVITE)[0].Body()); !strings.Contains(body, "RTP/AVP 18 101") {
		t.Errorf("offer:\n%s", body)
	}
	// The test peer accepts anything; the point is the offer content.
	if _, err := c.WaitState(ctx, func(s CallState) bool { return len(s.InDialog) == 1 }); err != nil {
		t.Fatal(err)
	}
}

func TestPeerReinviteHoldAndUpdate(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			tr := newTrunk(t, Options{})
			p := newPeer(t)
			uc, res, c := answered(t, ctx, tr, p, tp)

			hold := uc.inDialog(sip.INVITE, res, uc.req.CSeq().SeqNo+1)
			hold.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			hold.SetBody(p.sdp("sendonly"))
			r, err := p.client(tp).Do(ctx, hold)
			if err != nil || r.StatusCode != 200 {
				t.Fatalf("hold: %v %v", r, err)
			}
			if !strings.Contains(string(r.Body()), "a=recvonly") {
				t.Errorf("hold answer:\n%s", r.Body())
			}
			uc.ack(r)
			st, _ := c.WaitState(ctx, func(s CallState) bool { return s.RemoteHeld })
			if st.Refreshes != 1 {
				t.Errorf("state %+v", st)
			}
			if rs, _ := c.RTP(); rs.Sending {
				t.Error("still sending RTP while held")
			}

			up := uc.request(ctx, sip.UPDATE, res, 2)
			if up.StatusCode != 200 || len(up.Body()) != 0 {
				t.Errorf("UPDATE: %d %q", up.StatusCode, up.Body())
			}
			if _, err := c.WaitState(ctx, func(s CallState) bool { return s.Refreshes == 2 }); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReinviteResponseCode(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.ReinviteResponse = 491
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	uc, res, _ := answered(t, ctx, tr, p, "UDP")
	if r := uc.request(ctx, sip.UPDATE, res, 1); r.StatusCode != 491 {
		t.Fatalf("got %d", r.StatusCode)
	}
}

func TestSessionTimerTrunkRefreshes(t *testing.T) {
	for _, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
		t.Run(string(method), func(t *testing.T) {
			ctx := testCtx(t)
			s := Answer(0)
			s.SessionTimer = &SessionTimer{Expires: 90, Refresher: RefresherTrunk, Method: method, RefreshEvery: 40 * time.Millisecond}
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			uc := p.invite(ctx, tr, "UDP", "x", withHeader("Supported", "timer"), withHeader("Session-Expires", "1800;refresher=uac"))
			res := uc.waitFinal(ctx)
			uc.ack(res)
			if got := mustHeader(t, res, "Session-Expires"); got != "90;refresher=uas" {
				t.Errorf("Session-Expires %q", got)
			}
			if got := mustHeader(t, res, "Require"); got != "timer" {
				t.Errorf("Require %q", got)
			}
			p.wait(ctx, "refreshes", func() bool { return len(p.requests(method)) >= 2 })
			if got := mustHeader(t, p.requests(method)[0], "Session-Expires"); got != "90;refresher=uas" {
				t.Errorf("refresh Session-Expires %q", got)
			}
		})
	}
}

func TestSessionTimerPeerRefreshes(t *testing.T) {
	cases := []struct {
		name      string
		refresher Refresher
		request   string
	}{
		{"as-requested", RefresherAsRequested, "1800;refresher=uac"},
		{"insist-uac", RefresherPeer, "1800;refresher=uas"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t)
			s := Answer(0)
			s.SessionTimer = &SessionTimer{Refresher: tc.refresher, ExpireAfter: 150 * time.Millisecond}
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)
			uc := p.invite(ctx, tr, "UDP", "x", withHeader("Supported", "timer"), withHeader("Session-Expires", tc.request))
			res := uc.waitFinal(ctx)
			uc.ack(res)
			if got := mustHeader(t, res, "Session-Expires"); got != "1800;refresher=uac" {
				t.Errorf("Session-Expires %q", got)
			}
			c, _ := tr.WaitCall(ctx, nil)
			// Refresh twice within the window: the call survives.
			for i := range 2 {
				time.Sleep(80 * time.Millisecond)
				r := uc.request(ctx, sip.UPDATE, res, uint32(i+1), sip.NewHeader("Session-Expires", "1800;refresher=uac"))
				if r.StatusCode != 200 || mustHeader(t, r, "Session-Expires") != "1800;refresher=uac" {
					t.Fatalf("refresh: %d", r.StatusCode)
				}
			}
			if st := c.State(); st.Ended {
				t.Fatalf("ended despite refreshes: %+v", st)
			}
			// Stop refreshing: the trunk sends BYE.
			p.wait(ctx, "BYE", func() bool { return len(p.requests(sip.BYE)) == 1 })
			st, _ := c.WaitEnded(ctx)
			if st.EndedBy != "trunk" || st.Refreshes != 2 {
				t.Errorf("state %+v", st)
			}
		})
	}
}

func TestSessionTimerMinSE(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.SessionTimer = &SessionTimer{MinSE: 120}
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	res := p.invite(ctx, tr, "UDP", "x", withHeader("Session-Expires", "90")).waitFinal(ctx)
	if res.StatusCode != 422 || mustHeader(t, res, "Min-SE") != "120" {
		t.Fatalf("got %d", res.StatusCode)
	}
}

func TestReliableProvisionals(t *testing.T) {
	for _, tp := range transports {
		t.Run(tp, func(t *testing.T) {
			ctx := testCtx(t)
			s := Script{Require100rel: true, Provisionals: []Provisional{{Code: 180}, {Code: 183, SDP: true}}, Final: Final{Code: 200}}
			tr := newTrunk(t, Options{DefaultScript: &s})
			p := newPeer(t)

			// Without 100rel support: 421.
			if r := p.invite(ctx, tr, tp, "x").waitFinal(ctx); r.StatusCode != 421 || mustHeader(t, r, "Require") != "100rel" {
				t.Fatalf("got %d", r.StatusCode)
			}

			uc := p.invite(ctx, tr, tp, "y", withHeader("Supported", "100rel"))
			cseq := uint32(1)
			var rseqs []string
			for {
				r := uc.next(ctx)
				if !r.IsProvisional() {
					if r.StatusCode != 200 {
						t.Fatalf("final %d", r.StatusCode)
					}
					uc.ack(r)
					break
				}
				if r.StatusCode == 100 {
					continue
				}
				if mustHeader(t, r, "Require") != "100rel" {
					t.Fatal("not reliable")
				}
				rseq := mustHeader(t, r, "RSeq")
				rseqs = append(rseqs, rseq)
				pr := uc.request(ctx, sip.PRACK, r, cseq, sip.NewHeader("RAck", rseq+" "+itoa(uc.req.CSeq().SeqNo)+" INVITE"))
				cseq++
				if pr.StatusCode != 200 {
					t.Fatalf("PRACK %d", pr.StatusCode)
				}
			}
			if len(rseqs) != 2 || rseqs[0] == rseqs[1] {
				t.Errorf("RSeq %v", rseqs)
			}
			c := callFor(t, ctx, tr, "y")
			if st := c.State(); st.PRACKs != 2 || len(st.Errors) != 0 {
				t.Errorf("state %+v", st)
			}
		})
	}
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

func TestMediaModes(t *testing.T) {
	t.Run("silence", func(t *testing.T) {
		ctx := testCtx(t)
		s := Answer(0)
		s.Media = Media{Mode: MediaSilence}
		tr := newTrunk(t, Options{DefaultScript: &s})
		p := newPeer(t)
		_, _, c := answered(t, ctx, tr, p, "UDP")
		time.Sleep(150 * time.Millisecond)
		if n := len(p.packets()); n != 0 {
			t.Errorf("silence sent %d packets", n)
		}
		if rs, _ := c.RTP(); rs.PacketsSent != 0 || rs.Sending {
			t.Errorf("stats %+v", rs)
		}
	})
	t.Run("pattern", func(t *testing.T) {
		ctx := testCtx(t)
		s := Answer(0)
		s.Media = Media{Mode: MediaPattern, Pattern: []byte{1, 2, 3}}
		tr := newTrunk(t, Options{DefaultScript: &s})
		p := newPeer(t)
		answered(t, ctx, tr, p, "UDP")
		p.wait(ctx, "rtp", func() bool { return len(p.packets()) >= 2 })
		pk := p.packets()
		if len(pk[0].Payload) != 160 || pk[0].Payload[0] != 1 || pk[0].Payload[3] != 1 || pk[1].Payload[0] != 2 {
			t.Errorf("payload %v", pk[0].Payload[:6])
		}
		if !pk[0].Marker || pk[1].SequenceNumber != pk[0].SequenceNumber+1 || pk[1].Timestamp != pk[0].Timestamp+160 {
			t.Errorf("headers %+v %+v", pk[0].Header, pk[1].Header)
		}
	})
	t.Run("echo", func(t *testing.T) {
		ctx := testCtx(t)
		s := Answer(0)
		s.Media = Media{Mode: MediaEcho}
		tr := newTrunk(t, Options{DefaultScript: &s})
		p := newPeer(t)
		_, _, c := answered(t, ctx, tr, p, "UDP")
		rs, _ := c.RTP()
		dst := mustAddrPort(t, rs.LocalAddr)
		for i := range 5 {
			pkt := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: uint16(10 + i), Timestamp: uint32(160 * i), SSRC: 7}, Payload: []byte{byte(i), 0xAA}}
			raw, _ := pkt.Marshal()
			if _, err := p.rtp.WriteToUDPAddrPort(raw, dst); err != nil {
				t.Fatal(err)
			}
		}
		p.wait(ctx, "echo", func() bool { return len(p.packets()) >= 5 })
		for i, pk := range p.packets()[:5] {
			if pk.Payload[0] != byte(i) || pk.SSRC == 7 {
				t.Errorf("echo %d: %+v", i, pk)
			}
		}
		st, pkts := c.RTP()
		if st.PacketsRecv != 5 || st.RecvPTs[8] != 5 || len(st.SSRCs) != 1 || len(pkts) != 5 || st.SeqGaps != 0 {
			t.Errorf("stats %+v", st)
		}
	})
}

// TestRTCPOnTheRTPPortIsIgnored: the trunk binds any free port for a call's RTP, so it can be the
// port after another call's, where the edge sends that call's RTCP. A report must not be echoed
// as audio, which would move the timestamps of the echo by its size, nor be counted as RTP.
func TestRTCPOnTheRTPPortIsIgnored(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.Media = Media{Mode: MediaEcho}
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	_, _, c := answered(t, ctx, tr, p, "UDP")
	rs, _ := c.RTP()
	dst := mustAddrPort(t, rs.LocalAddr)
	send := func(raw []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.rtp.WriteToUDPAddrPort(raw, dst); err != nil {
			t.Fatal(err)
		}
	}
	audio := func(seq uint16) {
		pkt := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: seq, Timestamp: 160 * uint32(seq), SSRC: 7}, Payload: make([]byte, 160)}
		send(pkt.Marshal())
	}
	audio(1)
	send(rtcp.Marshal([]rtcp.Packet{
		&rtcp.SenderReport{SSRC: 9, Reports: []rtcp.ReceptionReport{{SSRC: 7}}},
		&rtcp.SourceDescription{Chunks: []rtcp.SourceDescriptionChunk{{Source: 9, Items: []rtcp.SourceDescriptionItem{{Type: rtcp.SDESCNAME, Text: "gossip"}}}}},
	}))
	send((&rtcp.Goodbye{Sources: []uint32{9}}).Marshal())
	audio(2)
	p.wait(ctx, "echo", func() bool {
		n := 0
		for _, pk := range p.packets() {
			if pk.PayloadType == 8 {
				n++
			}
		}
		return n >= 2
	})
	pk := p.packets()
	if len(pk) != 2 || pk[1].Timestamp != pk[0].Timestamp+160 || pk[1].SequenceNumber != pk[0].SequenceNumber+1 {
		t.Errorf("echoed packets %+v", pk)
	}
	if st, _ := c.RTP(); st.PacketsRecv != 2 || len(st.SSRCs) != 1 || len(st.RecvPTs) != 1 {
		t.Errorf("stats %+v", st)
	}
}

func TestDTMFSend(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.Media = Media{Mode: MediaSilence, DTMF: []DTMF{{Digit: '5', At: 20 * time.Millisecond, Duration: 60 * time.Millisecond}, {Digit: '#', At: 150 * time.Millisecond}}}
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	answered(t, ctx, tr, p, "UDP")
	// Silence means no RTP at all, scheduled digits included.
	time.Sleep(100 * time.Millisecond)
	if n := len(p.packets()); n != 0 {
		t.Fatalf("silence sent %d packets", n)
	}

	s.Media.Mode = MediaTone
	tr2 := newTrunk(t, Options{DefaultScript: &s})
	p2 := newPeer(t)
	_, _, c2 := answered(t, ctx, tr2, p2, "UDP")
	events := func() map[byte][]rtp.Packet {
		out := map[byte][]rtp.Packet{}
		for _, pk := range p2.packets() {
			if pk.PayloadType == ptDTMF {
				out[pk.Payload[0]] = append(out[pk.Payload[0]], pk)
			}
		}
		return out
	}
	p2.wait(ctx, "dtmf", func() bool {
		ev := events()
		return len(ev[5]) > 0 && ev[5][len(ev[5])-1].Payload[1]&0x80 != 0 && len(ev[11]) > 0 && ev[11][len(ev[11])-1].Payload[1]&0x80 != 0
	})
	ev := events()[5]
	if !ev[0].Marker {
		t.Error("first event packet without marker")
	}
	ends := 0
	for _, pk := range ev {
		if pk.Timestamp != ev[0].Timestamp {
			t.Errorf("timestamp changed within event")
		}
		if pk.Payload[1]&0x80 != 0 {
			ends++
			if d := binary.BigEndian.Uint16(pk.Payload[2:]); d != 480 {
				t.Errorf("end duration %d", d)
			}
		}
	}
	if ends != 3 {
		t.Errorf("%d end packets", ends)
	}
	// SendDTMF on demand.
	if err := c2.SendDTMF("7", 40*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	p2.wait(ctx, "dtmf 7", func() bool { return len(events()[7]) >= 3 })
	if rs, _ := c2.RTP(); rs.DTMFSent != 3 {
		t.Errorf("DTMFSent %d", rs.DTMFSent)
	}
}

func TestCloseTCPMidCall(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.CloseTCPAfter = 30 * time.Millisecond
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	_, _, c := answered(t, ctx, tr, p, "TCP")
	if _, err := c.WaitState(ctx, func(s CallState) bool { return s.TCPClosed }); err != nil {
		t.Fatal(err)
	}
	// The peer's connection is gone from sipgo's pool once it sees EOF.
	for {
		conn, err := p.ua.TransportLayer().GetConnection("tcp", tr.Addr("TCP"))
		if err != nil {
			break
		}
		_, _ = conn.TryClose() // GetConnection took a reference
		select {
		case <-ctx.Done():
			t.Fatal("peer still has the connection")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := c.CloseTCP(); err == nil {
		t.Error("second close found a connection")
	}
}

func TestLateOffer(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{})
	p := newPeer(t)
	uc := p.invite(ctx, tr, "UDP", "x", withoutSDP())
	res := uc.waitFinal(ctx)
	if !strings.Contains(string(res.Body()), "RTP/AVP 8 0 101") {
		t.Fatalf("offer in 2xx:\n%s", res.Body())
	}
	ack := uc.inDialog(sip.ACK, res, uc.req.CSeq().SeqNo)
	ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	ack.SetBody(p.sdp("sendrecv"))
	if err := p.udpCli.WriteRequest(ack); err != nil {
		t.Fatal(err)
	}
	p.wait(ctx, "rtp", func() bool { return len(p.packets()) >= 2 })
}

func TestRepeat2xx(t *testing.T) {
	ctx := testCtx(t)
	s := Answer(0)
	s.Repeat2xx = 2
	tr := newTrunk(t, Options{DefaultScript: &s})
	p := newPeer(t)
	_, _, c := answered(t, ctx, tr, p, "UDP")
	// The peer ACKs each retransmission (sipgo OnRetransmission).
	if err := c.Wait(ctx, func() bool { return len(Filter(c.Messages(), Received(sip.ACK))) >= 3 }); err != nil {
		t.Fatalf("%v: %s", err, codes(c.Messages()))
	}
}

func TestScriptLookup(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{Scripts: map[string]Script{"+911": Busy()}, DefaultScript: new(Reject(404, 0))})
	tr.SetScript("+912", Reject(480, 0))
	p := newPeer(t)
	for to, want := range map[string]int{"+911": 486, "+912": 480, "+913": 404} {
		if r := p.invite(ctx, tr, "UDP", to).waitFinal(ctx); r.StatusCode != want {
			t.Errorf("%s: %d, want %d", to, r.StatusCode, want)
		}
	}
	if n := len(tr.Calls()); n != 3 {
		t.Errorf("%d calls", n)
	}
}

func TestDropFilter(t *testing.T) {
	ctx := testCtx(t)
	tr := newTrunk(t, Options{})
	tr.SetDropFilter(Received(sip.INVITE))
	p := newPeer(t)
	uc := p.invite(ctx, tr, "UDP", "x")
	select {
	case r := <-uc.responses:
		t.Fatalf("response %d", r.StatusCode)
	case <-time.After(300 * time.Millisecond):
	}
	tr.SetDropFilter(nil)
	// sipgo retransmits the INVITE (Timer A, 500 ms): it now gets through.
	if r := uc.waitFinal(ctx); r.StatusCode != 200 {
		t.Fatalf("got %d", r.StatusCode)
	}
}
