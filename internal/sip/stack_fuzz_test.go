package sip

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/netguard"
)

// FuzzStackUDP and FuzzStackTCP (audit DOS-7) drive raw bytes through the real sipgo
// receive path: UDP and TCP transport, the stream parser, the read filter, the transaction
// layer and the stack's default handlers. sipgo has no recover on its read loops, so a
// panic there kills the fuzz worker (and the edge in production). FuzzSIPMessage covers
// only ParseMessage and FuzzSIPStream only the stream parser.

var fuzzStack struct {
	once sync.Once
	s    *Stack
	err  error
}

func sharedFuzzStack() (*Stack, error) {
	fuzzStack.once.Do(func() {
		f := netguard.NewSourceFilter(netguard.Limits{Rate: 1e9, Burst: 1 << 30, DialogRate: 1e9, DialogBurst: 1 << 30})
		f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
		s, err := New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f,
			Logger: slog.New(slog.DiscardHandler), TCPFirstMessageTimeout: time.Second, MaxTCPConnsPerIP: 1 << 20, MaxTCPConns: 1 << 20})
		if err != nil {
			fuzzStack.err = err
			return
		}
		fuzzStack.err = s.Start(context.Background())
		fuzzStack.s = s
	})
	return fuzzStack.s, fuzzStack.err
}

func stackSeeds(f *testing.F) {
	f.Add([]byte(sampleInvite), uint16(40))
	f.Add([]byte(buildRequest(reqOpts{method: "OPTIONS", from: netip.MustParseAddrPort("127.0.0.1:5999")})), uint16(10))
	f.Add([]byte(buildRequest(reqOpts{method: "CANCEL", from: netip.MustParseAddrPort("127.0.0.1:5999")})), uint16(3))
	f.Add([]byte(buildRequest(reqOpts{method: "BYE", toTag: "x", from: netip.MustParseAddrPort("127.0.0.1:5999")})), uint16(3))
	f.Add([]byte("SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP 127.0.0.1;branch=z9hG4bK1\r\nCSeq: 1 INVITE\r\nCall-ID: a\r\nContent-Length: 0\r\n\r\n"), uint16(5))
	f.Add([]byte("INVITE sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP 127.0.0.1:1;branch=z9hG4bK1;received=x;rport=99999\r\nContent-Length: 0\r\n\r\n"), uint16(5))
}

func FuzzStackUDP(f *testing.F) {
	stackSeeds(f)
	f.Fuzz(func(t *testing.T, b []byte, _ uint16) {
		s, err := sharedFuzzStack()
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(s.LocalAddr(UDP)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if len(b) > 65000 {
			b = b[:65000]
		}
		if _, err := c.Write(b); err != nil {
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Millisecond))
		var buf [2048]byte
		_, _ = c.Read(buf[:]) // a response, or nothing
	})
}

func FuzzStackTCP(f *testing.F) {
	stackSeeds(f)
	f.Fuzz(func(t *testing.T, b []byte, cut uint16) {
		s, err := sharedFuzzStack()
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.DialTCP("tcp4", nil, net.TCPAddrFromAddrPort(s.LocalAddr(TCP)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		k := int(cut) % (len(b) + 1)
		_ = c.SetNoDelay(true)
		_, _ = c.Write(b[:k])
		time.Sleep(200 * time.Microsecond) // let the edge read the first part on its own
		_, _ = c.Write(b[k:])
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Millisecond))
		var buf [2048]byte
		_, _ = c.Read(buf[:])
	})
}
