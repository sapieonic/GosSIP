package dialog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/sapieonic/gossip/internal/sip"
)

// FuzzByeFromRecord (audit DOS-7) decodes a journal dialog Record from arbitrary
// JSON (as recovery does at boot) and builds the BYE from it over a network that never
// sends. It must never panic: a panic in recovery at boot is a crash loop.
func FuzzByeFromRecord(f *testing.F) {
	f.Add([]byte(`{"call_id":"c","local_tag":"l","remote_tag":"r","local_uri":"sip:a@203.0.113.10","remote_uri":"sip:b@carrier.example","remote_target":"sip:t@198.51.100.7:5060","route_set":["<sip:198.51.100.7;lr>"],"cseq":1048618,"transport":"UDP","dest":"198.51.100.7:5060"}`))
	f.Add([]byte(`{"call_id":"c","local_tag":"l","remote_tag":"r","local_uri":"sip:a@h","remote_uri":"sips:b@h;transport=tcp","remote_target":"sip:[::1]:1","route_set":["<>","<sip:@>"],"cseq":4294967295,"transport":"TCP","dest":"[::1]:5060","redial":"1.2.3.4:1"}`))
	l, err := newLayer(&fakeNet{}, Config{Logger: testLogger(), Clock: newFakeClock()})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var r Record
		if json.Unmarshal(b, &r) != nil {
			return
		}
		err := l.ByeFromRecord(context.Background(), r, sip.Q850Reason(16, "normal_call_clearing"))
		if err == nil {
			t.Fatal("BYE sent over a network that cannot send")
		}
		if r.Valid() && !errors.Is(err, ErrInvalidRecord) && !errors.Is(err, errNoNetwork) {
			t.Fatalf("unexpected error %v", err)
		}
	})
}
