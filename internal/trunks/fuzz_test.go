package trunks

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

// FuzzValidate decodes arbitrary JSON as a PUT body and validates it: no
// panic, and anything accepted is within the contract's bounds.
func FuzzValidate(f *testing.F) {
	if b, err := os.ReadFile("../../api/fixtures/trunk-put-request.json"); err == nil {
		f.Add(b)
	}
	f.Add([]byte(`{"host":"a.b","transport":"tcp","auth":{"mode":"ip"},"number_format":"national","caller_id_header":"from","max_channels":1,"cps":0.5,"codecs":["pcmu"],"inbound_source_cidrs":["45.10.0.0/16"]}`))
	f.Add([]byte(`{"codecs":[],"options":{"interval_s":5},"register":{"enabled":true}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		var spec Spec
		if json.Unmarshal(body, &spec) != nil {
			return
		}
		s, err := Validate(spec)
		if err != nil {
			var ve *ValidationError
			if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.First().Field == "" || ve.First().Problem == "" {
				t.Fatalf("bad error %#v", err)
			}
			return
		}
		if s.Port < 1 || s.Port > 65535 || s.MaxChannels < 1 || s.MaxChannels > 10000 || !(s.CPS > 0 && s.CPS <= 1000) ||
			len(s.Codecs) < 1 || len(s.Codecs) > 2 || s.Options.Interval <= 0 || s.Transport == "" || s.NumberFormat == "" {
			t.Fatalf("accepted out-of-bounds settings %+v", s)
		}
		for _, p := range s.InboundSourceCIDRs {
			if !p.Addr().Is4() || p.Bits() < MinSourcePrefixBits || p.Masked() != p {
				t.Fatalf("accepted source %s", p)
			}
		}
		if s.Register.Enabled && !s.Auth.Digest() {
			t.Fatal("register without digest accepted")
		}
	})
}

// FuzzCursor: decodeCursor never panics and round-trips what it issues.
func FuzzCursor(f *testing.F) {
	f.Add("")
	f.Add(encodeCursor("main"))
	f.Add("!!!")
	f.Fuzz(func(t *testing.T, c string) {
		id, err := decodeCursor(c)
		if err != nil || id == "" {
			return
		}
		if !ValidID(id) {
			t.Fatalf("decoded invalid id %q", id)
		}
		if again, err := decodeCursor(encodeCursor(id)); err != nil || again != id {
			t.Fatalf("round trip %q → %q, %v", id, again, err)
		}
	})
}
