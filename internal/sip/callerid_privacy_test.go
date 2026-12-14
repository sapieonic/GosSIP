package sip

import (
	"testing"

	siplib "github.com/emiago/sipgo/sip"
)

// A caller who withheld their number (RFC 3323 and RFC 3325: Privacy id, header or
// user) is presented as anonymous, without the asserted number or display name, as the
// contract promises (api/schemas/common.json PartyNumber; ADR 0040).
func TestCallerIDHonoursPrivacy(t *testing.T) {
	base := "INVITE sip:+442071234567@203.0.113.10 SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 198.51.100.7;branch=z9hG4bK1\r\n" +
		"From: \"Anonymous\" <sip:anonymous@anonymous.invalid>;tag=1\r\n" +
		"To: <sip:+442071234567@203.0.113.10>\r\n" +
		"P-Asserted-Identity: \"Jane Caller\" <sip:+447700900123@198.51.100.7>\r\n" +
		"Call-ID: x\r\nCSeq: 1 INVITE\r\n"
	withheld := Identity{User: "anonymous", Header: "Privacy"}
	shown := Identity{User: "+447700900123", Display: "Jane Caller", Header: HeaderPAI}
	tests := []struct {
		privacy string
		want    Identity
	}{
		{"Privacy: id\r\n", withheld},
		{"Privacy: id;critical\r\n", withheld},
		{"Privacy: ID\r\n", withheld},
		{"Privacy: header\r\n", withheld},
		{"Privacy: user\r\n", withheld},
		{"Privacy: session; id\r\n", withheld},
		{"Privacy: none\r\nPrivacy: id\r\n", withheld},
		{"Privacy: none\r\n", shown},
		{"Privacy: session\r\n", shown},
		{"", shown},
	}
	for _, tt := range tests {
		m, err := ParseMessage([]byte(base + tt.privacy + "Content-Length: 0\r\n\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		got, ok := CallerID(m.(*siplib.Request))
		if !ok || got != tt.want {
			t.Errorf("CallerID with %q = %+v, %v; want %+v", tt.privacy, got, ok, tt.want)
		}
	}
}
