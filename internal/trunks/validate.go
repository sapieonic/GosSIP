package trunks

import (
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/sip"
)

// Values of FieldError.Problem. Schema keywords keep their JSON Schema
// spelling (the API's invalid_request example uses "maximum"); the others
// are checks the schema cannot express.
const (
	ProblemRequired         = "required"
	ProblemEnum             = "enum"
	ProblemPattern          = "pattern"
	ProblemMinimum          = "minimum"
	ProblemMaximum          = "maximum"
	ProblemExclusiveMinimum = "exclusiveMinimum"
	ProblemMinLength        = "minLength"
	ProblemMaxLength        = "maxLength"
	ProblemMinItems         = "minItems"
	ProblemMaxItems         = "maxItems"
	ProblemUniqueItems      = "uniqueItems"
	// ProblemDigestRequired: register.enabled needs auth.mode digest.
	ProblemDigestRequired = "digest_required"
	// ProblemInvalidCIDR: not an IPv4 prefix, or host bits are set.
	ProblemInvalidCIDR = "invalid_cidr"
	// ProblemTooBroad: an inbound source prefix shorter than MinSourcePrefixBits.
	ProblemTooBroad = "too_broad"
	// ProblemNotIPv4: an IP literal host that is not IPv4 (the SIP stack is IPv4 only).
	ProblemNotIPv4 = "not_ipv4"
	// ProblemInvalidCursor: a list cursor this registry did not issue.
	ProblemInvalidCursor = "invalid_cursor"
)

// MinSourcePrefixBits is the shortest inbound source prefix accepted, so one
// entry cannot open the SIP allowlist to a large part of the Internet.
// Keeping non-public addresses out is the HostGuard's job: PublicGuard
// refuses a prefix that overlaps any non-public range, including ranges
// narrower than this floor (such as 192.0.2.0/24 inside 192.0.0.0/16).
const MinSourcePrefixBits = 16

// FieldError is one invalid field: Field and Problem become the details of
// the invalid_request API error, Message its message.
type FieldError struct {
	Field   string
	Problem string
	Message string
}

func (e *FieldError) Error() string { return e.Message }

// ValidationError lists every invalid field of a Spec, in field order.
type ValidationError struct {
	Fields []*FieldError
}

func (e *ValidationError) Error() string {
	msgs := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		msgs[i] = f.Message
	}
	return "invalid trunk: " + strings.Join(msgs, "; ")
}

// First returns the first invalid field (the one reported in the API error).
func (e *ValidationError) First() *FieldError { return e.Fields[0] }

var (
	trunkIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	countryCodePattern = regexp.MustCompile(`^[1-9][0-9]{0,2}$`)
	prefixPattern      = regexp.MustCompile(`^\+[0-9]{1,15}$`)
	cidrPattern        = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$`)
	contactUserPattern = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,64}$`)
	// usernamePattern keeps auth.username safe where it is written unescaped:
	// the user part of From, To and Contact, and the digest username="...".
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_.+-]*$`)
)

// ValidID reports whether id matches common.json#/$defs/TrunkId.
func ValidID(id string) bool { return trunkIDPattern.MatchString(id) }

type validator struct{ errs []*FieldError }

func (v *validator) add(field, problem, format string, args ...any) {
	v.errs = append(v.errs, &FieldError{Field: field, Problem: problem, Message: field + " " + fmt.Sprintf(format, args...)})
}

func (v *validator) intRange(field string, n, lo, hi int) {
	switch {
	case n < lo:
		v.add(field, ProblemMinimum, "must be at least %d", lo)
	case n > hi:
		v.add(field, ProblemMaximum, "must be at most %d", hi)
	}
}

func (v *validator) length(field, s string, lo, hi int) {
	switch n := len([]rune(s)); {
	case n < lo:
		v.add(field, ProblemMinLength, "must be at least %d characters", lo)
	case n > hi:
		v.add(field, ProblemMaxLength, "must be at most %d characters", hi)
	}
}

// Validate checks spec against the TrunkPutRequest schema and the rules the
// schema cannot express, and returns the settings with every default applied.
// The error is a *ValidationError. The host is not resolved here and inbound
// source prefixes are not checked for public addresses; Registry.Put does
// both through its HostGuard.
func Validate(spec Spec) (Settings, error) {
	var v validator
	s := Settings{
		Host:        strings.TrimSpace(spec.Host),
		Port:        DefaultPort,
		CountryCode: DefaultCountryCode,
		MaxChannels: spec.MaxChannels,
		CPS:         spec.CPS,
		Codecs:      []Codec{CodecPCMA, CodecPCMU},
		Options:     Options{Enabled: true, Interval: DefaultOptionsInterval},
	}

	switch {
	case spec.Host == "":
		v.add("host", ProblemRequired, "is required")
	case s.Host != spec.Host:
		v.add("host", ProblemPattern, "must not contain spaces")
	default:
		v.length("host", spec.Host, 1, 253)
		if a, err := netip.ParseAddr(strings.Trim(spec.Host, "[]")); err == nil && !a.Unmap().Is4() {
			v.add("host", ProblemNotIPv4, "must be a DNS name or an IPv4 address")
		}
	}
	if spec.Port != nil {
		v.intRange("port", *spec.Port, 1, 65535)
		s.Port = *spec.Port
	}
	switch spec.Transport {
	case "":
		v.add("transport", ProblemRequired, "is required")
	case "udp":
		s.Transport = sip.UDP
	case "tcp":
		s.Transport = sip.TCP
	default:
		v.add("transport", ProblemEnum, "must be udp or tcp")
	}

	s.Auth = validateAuth(&v, spec.Auth)

	if r := spec.Register; r != nil {
		s.Register.Enabled = r.Enabled
		s.Register.Expires = DefaultRegisterExpires * time.Second
		if r.ExpiresS != nil {
			v.intRange("register.expires_s", *r.ExpiresS, 60, 86400)
			s.Register.Expires = time.Duration(*r.ExpiresS) * time.Second
		}
		if r.ContactUser != nil {
			if !contactUserPattern.MatchString(*r.ContactUser) {
				v.add("register.contact_user", ProblemPattern, "must be 1 to 64 of A-Z a-z 0-9 _ . + -")
			}
			s.Register.ContactUser = *r.ContactUser
		}
		if r.Enabled && spec.Auth.Mode != AuthDigest {
			v.add("auth.mode", ProblemDigestRequired, "must be digest when register.enabled is true")
		}
	} else {
		s.Register.Expires = DefaultRegisterExpires * time.Second
	}
	if s.Register.ContactUser == "" {
		s.Register.ContactUser = s.Auth.Username
	}

	if spec.NumberFormat == "" {
		v.add("number_format", ProblemRequired, "is required")
	} else if f, err := sip.ParseNumberFormat(spec.NumberFormat); err != nil {
		v.add("number_format", ProblemEnum, "must be one of e164_plus, e164_digits, national_0, national")
	} else {
		s.NumberFormat = f
	}
	if spec.CountryCode != nil {
		if !countryCodePattern.MatchString(*spec.CountryCode) {
			v.add("country_code", ProblemPattern, "must be 1 to 3 digits not starting with 0")
		}
		s.CountryCode = *spec.CountryCode
	}
	if spec.CallerIDHeader == "" {
		v.add("caller_id_header", ProblemRequired, "is required")
	} else if h, err := sip.ParseCallerIDHeader(spec.CallerIDHeader); err != nil {
		v.add("caller_id_header", ProblemEnum, "must be one of from, p_asserted_identity, p_preferred_identity")
	} else {
		s.CallerIDHeader = h
	}

	s.AllowedPrefixes = validatePrefixes(&v, "allowed_prefixes", spec.AllowedPrefixes)
	s.AllowedCallerIDs = validatePrefixes(&v, "allowed_caller_ids", spec.AllowedCallerIDs)

	s.InboundSourceCIDRs = validateCIDRs(&v, spec.InboundSourceCIDRs)

	v.intRange("max_channels", spec.MaxChannels, 1, 10000)
	switch {
	case math.IsNaN(spec.CPS) || spec.CPS <= 0:
		v.add("cps", ProblemExclusiveMinimum, "must be greater than 0")
	case spec.CPS > 1000:
		v.add("cps", ProblemMaximum, "must be at most 1000")
	}

	if spec.Codecs != nil {
		s.Codecs = validateCodecs(&v, spec.Codecs)
	}

	if o := spec.Options; o != nil {
		if o.Enabled != nil {
			s.Options.Enabled = *o.Enabled
		}
		if o.IntervalS != nil {
			v.intRange("options.interval_s", *o.IntervalS, 10, 300)
			s.Options.Interval = time.Duration(*o.IntervalS) * time.Second
		}
	}

	if len(v.errs) > 0 {
		return Settings{}, &ValidationError{Fields: v.errs}
	}
	return s, nil
}

func validateAuth(v *validator, a AuthSpec) Auth {
	out := Auth{Mode: a.Mode, Password: a.Password}
	switch a.Mode {
	case "":
		v.add("auth.mode", ProblemRequired, "is required")
	case AuthIP, AuthDigest:
	default:
		v.add("auth.mode", ProblemEnum, "must be ip or digest")
	}
	if a.Username != nil {
		v.length("auth.username", *a.Username, 1, 128)
		if !usernamePattern.MatchString(*a.Username) {
			v.add("auth.username", ProblemPattern, "must be 1 to 128 of A-Z a-z 0-9 _ . + -")
		}
		out.Username = *a.Username
	} else if a.Mode == AuthDigest {
		v.add("auth.username", ProblemRequired, "is required when auth.mode is digest")
	}
	switch {
	case a.Password.IsZero() && a.Mode == AuthDigest:
		v.add("auth.password", ProblemRequired, "is required when auth.mode is digest")
	case !a.Password.IsZero():
		// Measured without printing the value.
		if n := len([]rune(a.Password.Reveal())); n > 256 {
			v.add("auth.password", ProblemMaxLength, "must be at most 256 characters")
		}
	}
	if a.Realm != nil {
		v.length("auth.realm", *a.Realm, 0, 256)
		out.Realm = *a.Realm
	}
	return out
}

func validateCIDRs(v *validator, cidrs []string) []netip.Prefix {
	if len(cidrs) > 32 {
		v.add("inbound_source_cidrs", ProblemMaxItems, "must have at most 32 items")
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for i, c := range cidrs {
		field := fmt.Sprintf("inbound_source_cidrs[%d]", i)
		if !cidrPattern.MatchString(c) {
			v.add(field, ProblemPattern, "must be an IPv4 prefix such as 203.0.113.10/32")
			continue
		}
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() {
			v.add(field, ProblemInvalidCIDR, "is not a valid IPv4 prefix")
			continue
		}
		if p.Masked() != p {
			v.add(field, ProblemInvalidCIDR, "has host bits set (did you mean %s?)", p.Masked())
			continue
		}
		if p.Bits() < MinSourcePrefixBits {
			v.add(field, ProblemTooBroad, "must be /%d or longer", MinSourcePrefixBits)
			continue
		}
		out = append(out, p)
	}
	return out
}

func validateCodecs(v *validator, codecs []string) []Codec {
	switch {
	case len(codecs) < 1:
		v.add("codecs", ProblemMinItems, "must have at least 1 item")
	case len(codecs) > 2:
		v.add("codecs", ProblemMaxItems, "must have at most 2 items")
	}
	out := make([]Codec, 0, len(codecs))
	for i, c := range codecs {
		cc := Codec(c)
		if cc != CodecPCMA && cc != CodecPCMU {
			v.add(fmt.Sprintf("codecs[%d]", i), ProblemEnum, "must be pcma or pcmu")
			continue
		}
		for _, seen := range out {
			if seen == cc {
				v.add("codecs", ProblemUniqueItems, "must not repeat %s", c)
			}
		}
		out = append(out, cc)
	}
	return out
}

// validatePrefixes checks a list of E.164 prefixes (at most 64) and returns a copy.
func validatePrefixes(v *validator, field string, list []string) []string {
	if len(list) > 64 {
		v.add(field, ProblemMaxItems, "must have at most 64 items")
	}
	for i, p := range list {
		if !prefixPattern.MatchString(p) {
			v.add(fmt.Sprintf("%s[%d]", field, i), ProblemPattern, "must be '+' followed by 1 to 15 digits")
		}
	}
	return append([]string(nil), list...)
}
