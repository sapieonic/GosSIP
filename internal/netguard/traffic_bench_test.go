package netguard

import "testing"

// bye11 is a BYE with 11 headers, as a carrier sends one inside a dialog.
const bye11 = "BYE sip:+15551234567@203.0.113.10:5060;transport=udp SIP/2.0\r\n" +
	"Via: SIP/2.0/UDP 198.51.100.7:5060;branch=z9hG4bK776asdhds;rport\r\n" +
	"Max-Forwards: 70\r\n" +
	"From: <sip:+15557654321@198.51.100.7>;tag=a73kszlfl\r\n" +
	"To: \"Edge\" <sip:+15551234567@203.0.113.10>;tag=edge-1234abcd\r\n" +
	"Call-ID: 1j9FpLxk3uxtm8tn@198.51.100.7\r\n" +
	"CSeq: 2 BYE\r\n" +
	"Contact: <sip:+15557654321@198.51.100.7:5060>\r\n" +
	"User-Agent: Carrier SBC 4.2\r\n" +
	"Reason: Q.850;cause=16;text=\"Normal call clearing\"\r\n" +
	"Allow: INVITE, ACK, CANCEL, BYE, OPTIONS\r\n" +
	"Content-Length: 0\r\n\r\n"

func BenchmarkClassifySIP(b *testing.B) {
	in := []byte(bye11)
	b.ReportAllocs()
	for b.Loop() {
		ClassifySIP(in)
	}
}

func BenchmarkClassifySIPKnown(b *testing.B) {
	in := []byte(bye11)
	known := func(_, _ []byte) bool { return true }
	b.ReportAllocs()
	for b.Loop() {
		ClassifySIPKnown(in, known)
	}
}
