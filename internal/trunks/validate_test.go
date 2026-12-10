package trunks

import (
	"errors"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

func TestValidateDefaults(t *testing.T) {
	s, err := Validate(validSpec())
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{
		Host:           "sip.carrier.test",
		Port:           5060,
		Transport:      sip.UDP,
		Auth:           Auth{Mode: AuthDigest, Username: "acct_1", Password: core.Secret("pw-for-tests")},
		Register:       Register{Expires: time.Hour, ContactUser: "acct_1"},
		NumberFormat:   sip.FormatE164Plus,
		CountryCode:    "91",
		CallerIDHeader: sip.CallerIDFrom,
		MaxChannels:    10,
		CPS:            2,
		Codecs:         []Codec{CodecPCMA, CodecPCMU},
		Options:        Options{Enabled: true, Interval: 30 * time.Second},
	}
	s.AllowedPrefixes, s.InboundSourceCIDRs = nil, nil
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got  %+v\nwant %+v", s, want)
	}

	full := validSpec()
	full.Port = ptr(5080)
	full.Register = &RegisterSpec{Enabled: true, ExpiresS: ptr(600), ContactUser: ptr("918045671234")}
	full.Options = &OptionsSpec{Enabled: ptr(false), IntervalS: ptr(60)}
	full.CountryCode = ptr("1")
	full.Codecs = []string{"pcmu", "pcma"}
	full.InboundSourceCIDRs = []string{"45.10.0.0/16"}
	s, err = Validate(full)
	if err != nil {
		t.Fatal(err)
	}
	if s.Port != 5080 || !s.Register.Enabled || s.Register.Expires != 10*time.Minute || s.Register.ContactUser != "918045671234" ||
		s.Options.Enabled || s.Options.Interval != time.Minute || s.CountryCode != "1" || s.Codecs[0] != CodecPCMU ||
		s.InboundSourceCIDRs[0] != netip.MustParsePrefix("45.10.0.0/16") {
		t.Fatalf("settings %+v", s)
	}
	ip := validSpec()
	ip.Auth = AuthSpec{Mode: AuthIP}
	if _, err := Validate(ip); err != nil {
		t.Fatalf("ip auth without credentials: %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*Spec)
		field   string
		problem string
	}{
		{"host missing", func(s *Spec) { s.Host = "" }, "host", ProblemRequired},
		{"host too long", func(s *Spec) { s.Host = strings.Repeat("a", 254) }, "host", ProblemMaxLength},
		{"host spaces", func(s *Spec) { s.Host = " sip.carrier.test" }, "host", ProblemPattern},
		{"host ipv6", func(s *Spec) { s.Host = "2001:4860::1" }, "host", ProblemNotIPv4},
		{"port 0", func(s *Spec) { s.Port = ptr(0) }, "port", ProblemMinimum},
		{"port big", func(s *Spec) { s.Port = ptr(65536) }, "port", ProblemMaximum},
		{"transport missing", func(s *Spec) { s.Transport = "" }, "transport", ProblemRequired},
		{"transport tls", func(s *Spec) { s.Transport = "tls" }, "transport", ProblemEnum},
		{"transport upper", func(s *Spec) { s.Transport = "UDP" }, "transport", ProblemEnum},
		{"auth mode missing", func(s *Spec) { s.Auth.Mode = "" }, "auth.mode", ProblemRequired},
		{"auth mode bad", func(s *Spec) { s.Auth.Mode = "basic" }, "auth.mode", ProblemEnum},
		{"digest without username", func(s *Spec) { s.Auth.Username = nil }, "auth.username", ProblemRequired},
		{"digest without password", func(s *Spec) { s.Auth.Password = "" }, "auth.password", ProblemRequired},
		{"empty username", func(s *Spec) { s.Auth.Username = ptr("") }, "auth.username", ProblemMinLength},
		{"long username", func(s *Spec) { s.Auth.Username = ptr(strings.Repeat("u", 129)) }, "auth.username", ProblemMaxLength},
		{"username CRLF", func(s *Spec) { s.Auth.Username = ptr("acct\r\nX-Injected: 1") }, "auth.username", ProblemPattern},
		{"username space", func(s *Spec) { s.Auth.Username = ptr("acct 1") }, "auth.username", ProblemPattern},
		{"username at", func(s *Spec) { s.Auth.Username = ptr("acct@sip.carrier.test") }, "auth.username", ProblemPattern},
		{"username quote", func(s *Spec) { s.Auth.Username = ptr(`acct"`) }, "auth.username", ProblemPattern},
		{"long password", func(s *Spec) { s.Auth.Password = core.Secret(strings.Repeat("p", 257)) }, "auth.password", ProblemMaxLength},
		{"long realm", func(s *Spec) { s.Auth.Realm = ptr(strings.Repeat("r", 257)) }, "auth.realm", ProblemMaxLength},
		{"register with ip auth", func(s *Spec) {
			s.Auth = AuthSpec{Mode: AuthIP}
			s.Register = &RegisterSpec{Enabled: true}
		}, "auth.mode", ProblemDigestRequired},
		{"register expires low", func(s *Spec) { s.Register = &RegisterSpec{ExpiresS: ptr(59)} }, "register.expires_s", ProblemMinimum},
		{"register expires high", func(s *Spec) { s.Register = &RegisterSpec{ExpiresS: ptr(86401)} }, "register.expires_s", ProblemMaximum},
		{"contact user bad", func(s *Spec) { s.Register = &RegisterSpec{ContactUser: ptr("a b")} }, "register.contact_user", ProblemPattern},
		{"number format missing", func(s *Spec) { s.NumberFormat = "" }, "number_format", ProblemRequired},
		{"number format bad", func(s *Spec) { s.NumberFormat = "e164" }, "number_format", ProblemEnum},
		{"country code zero", func(s *Spec) { s.CountryCode = ptr("091") }, "country_code", ProblemPattern},
		{"country code long", func(s *Spec) { s.CountryCode = ptr("1234") }, "country_code", ProblemPattern},
		{"caller id header missing", func(s *Spec) { s.CallerIDHeader = "" }, "caller_id_header", ProblemRequired},
		{"caller id header bad", func(s *Spec) { s.CallerIDHeader = "pai" }, "caller_id_header", ProblemEnum},
		{"prefix without plus", func(s *Spec) { s.AllowedPrefixes = []string{"+91", "44"} }, "allowed_prefixes[1]", ProblemPattern},
		{"too many prefixes", func(s *Spec) { s.AllowedPrefixes = make([]string, 65) }, "allowed_prefixes", ProblemMaxItems},
		{"cidr pattern", func(s *Spec) { s.InboundSourceCIDRs = []string{"45.10.20.30"} }, "inbound_source_cidrs[0]", ProblemPattern},
		{"cidr octet", func(s *Spec) { s.InboundSourceCIDRs = []string{"45.10.20.300/32"} }, "inbound_source_cidrs[0]", ProblemInvalidCIDR},
		{"cidr bits", func(s *Spec) { s.InboundSourceCIDRs = []string{"45.10.20.30/33"} }, "inbound_source_cidrs[0]", ProblemInvalidCIDR},
		{"cidr host bits", func(s *Spec) { s.InboundSourceCIDRs = []string{"45.10.20.30/24"} }, "inbound_source_cidrs[0]", ProblemInvalidCIDR},
		{"cidr too broad", func(s *Spec) { s.InboundSourceCIDRs = []string{"160.0.0.0/3"} }, "inbound_source_cidrs[0]", ProblemTooBroad},
		{"too many cidrs", func(s *Spec) { s.InboundSourceCIDRs = make([]string, 33) }, "inbound_source_cidrs", ProblemMaxItems},
		{"max channels 0", func(s *Spec) { s.MaxChannels = 0 }, "max_channels", ProblemMinimum},
		{"max channels big", func(s *Spec) { s.MaxChannels = 10001 }, "max_channels", ProblemMaximum},
		{"cps 0", func(s *Spec) { s.CPS = 0 }, "cps", ProblemExclusiveMinimum},
		{"cps negative", func(s *Spec) { s.CPS = -1 }, "cps", ProblemExclusiveMinimum},
		{"cps NaN", func(s *Spec) { s.CPS = math.NaN() }, "cps", ProblemExclusiveMinimum},
		{"cps big", func(s *Spec) { s.CPS = 1000.5 }, "cps", ProblemMaximum},
		{"codecs empty", func(s *Spec) { s.Codecs = []string{} }, "codecs", ProblemMinItems},
		{"codecs three", func(s *Spec) { s.Codecs = []string{"pcma", "pcmu", "pcma"} }, "codecs", ProblemMaxItems},
		{"codec unknown", func(s *Spec) { s.Codecs = []string{"opus"} }, "codecs[0]", ProblemEnum},
		{"codec repeated", func(s *Spec) { s.Codecs = []string{"pcma", "pcma"} }, "codecs", ProblemUniqueItems},
		{"interval low", func(s *Spec) { s.Options = &OptionsSpec{IntervalS: ptr(9)} }, "options.interval_s", ProblemMinimum},
		{"interval high", func(s *Spec) { s.Options = &OptionsSpec{IntervalS: ptr(301)} }, "options.interval_s", ProblemMaximum},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSpec()
			tt.mod(&s)
			_, err := Validate(s)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want *ValidationError", err)
			}
			found := false
			for _, f := range ve.Fields {
				if f.Field == tt.field && f.Problem == tt.problem {
					found = true
				}
				if strings.Contains(f.Message, "pw-for-tests") {
					t.Fatalf("message leaks the password: %s", f.Message)
				}
			}
			if !found {
				t.Fatalf("errors %v, want %s/%s", ve, tt.field, tt.problem)
			}
		})
	}
}

func TestValidateReportsEveryField(t *testing.T) {
	_, err := Validate(Spec{})
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatal(err)
	}
	var fields []string
	for _, f := range ve.Fields {
		fields = append(fields, f.Field)
	}
	want := []string{"host", "transport", "auth.mode", "number_format", "caller_id_header", "max_channels", "cps"}
	if !reflect.DeepEqual(fields, want) {
		t.Fatalf("fields %v, want %v", fields, want)
	}
	if ve.First().Field != "host" || !strings.Contains(ve.Error(), "host is required") {
		t.Fatalf("first %+v, error %q", ve.First(), ve.Error())
	}
}
