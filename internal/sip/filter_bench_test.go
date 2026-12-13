package sip

import (
	"net"
	"net/netip"
	"testing"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
)

// BenchmarkReadFilterKnownDialog is the read filter's cost for one UDP datagram that
// carries a request of a known dialog (a BYE, an in-dialog OPTIONS): the classifier and
// the KnownDialog lookup run for every such datagram (review nit 1).
func BenchmarkReadFilterKnownDialog(b *testing.B) {
	const callID, tag = "01KBZ3V8Q6W2M5N7P9R1T3X5Y7@203.0.113.250", "0123456789abcdef0123456789abcdef"
	f := netguard.NewSourceFilter(netguard.Limits{KnownRate: 1e12, KnownBurst: 1 << 30})
	f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	s, err := New(Config{BindIP: loopback, ExternalIP: extIP, Filter: f, KnownDialog: knownDialog(callID, tag)})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	from := netip.MustParseAddrPort("127.0.0.1:5099")
	msg := []byte(buildRequest(reqOpts{method: "OPTIONS", from: from, callID: callID, toTag: tag, cseq: 7}))
	props := siplib.TransportReadProps{Transport: string(UDP), RemoteAddr: net.UDPAddrFromAddrPort(from),
		LocalAddr: net.UDPAddrFromAddrPort(s.LocalAddr(UDP))}
	if out, _ := s.readFilter(props, msg); out == nil {
		b.Fatal("known-dialog datagram dropped")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if out, _ := s.readFilter(props, msg); out == nil {
			b.Fatal("dropped")
		}
	}
}
