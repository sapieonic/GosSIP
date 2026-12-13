package trunks

import (
	"net/netip"
	"slices"
	"strings"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/limits"
	"github.com/sapieonic/gossip/internal/sip"
)

// Target is a snapshot of everything needed to send SIP to a trunk: a dial,
// a probe or a REGISTER. It is a copy, so a call keeps the settings it
// started with when the trunk is replaced (api/openapi.yaml, PUT trunk).
type Target struct {
	Key       core.TrunkKey
	Host      string       // as configured; used in the Request-URI
	Addresses []netip.Addr // pinned at PUT; SIP is only ever sent to these
	Port      int
	Transport sip.Transport

	Auth     Auth
	Register Register

	NumberFormat   sip.NumberFormat
	CountryCode    string
	CallerIDHeader sip.CallerIDHeader
	// AllowedPrefixes is the effective destination allowlist: the trunk's
	// allowed_prefixes narrowed by the edge-wide Config.AllowedDestinationPrefixes
	// (each number must match both). Empty allows any number unless noDestination.
	AllowedPrefixes []string
	// AllowedCallerIDs are the caller ids (E.164 prefixes) the trunk accepts in
	// from; empty allows any.
	AllowedCallerIDs []string
	Codecs           []Codec // preference order

	MaxChannels int
	CPS         float64
	// Generation changes on every PUT of the trunk.
	Generation uint64

	// noDestination is set when the trunk's and the edge's allowlists have no
	// number in common: every destination is refused.
	noDestination bool
}

func (r *record) target() Target {
	s := r.settings.clone()
	return Target{
		Key:              r.key,
		Host:             s.Host,
		Addresses:        slices.Clone(r.addrs),
		Port:             s.Port,
		Transport:        s.Transport,
		Auth:             s.Auth,
		Register:         s.Register,
		NumberFormat:     s.NumberFormat,
		CountryCode:      s.CountryCode,
		CallerIDHeader:   s.CallerIDHeader,
		AllowedPrefixes:  s.AllowedPrefixes,
		AllowedCallerIDs: s.AllowedCallerIDs,
		Codecs:           s.Codecs,
		MaxChannels:      s.MaxChannels,
		CPS:              s.CPS,
		Generation:       r.gen,
	}
}

// withEdgePrefixes narrows the target's destination allowlist by the edge-wide one.
// A number matches the result exactly when it matches both lists: of each pair of
// prefixes where one extends the other, the longer is kept.
func (t Target) withEdgePrefixes(edge []string) Target {
	if len(edge) == 0 {
		return t
	}
	if len(t.AllowedPrefixes) == 0 {
		t.AllowedPrefixes = slices.Clone(edge)
		return t
	}
	out := []string{}
	for _, a := range t.AllowedPrefixes {
		for _, b := range edge {
			longer := ""
			switch {
			case strings.HasPrefix(a, b):
				longer = a
			case strings.HasPrefix(b, a):
				longer = b
			}
			if longer != "" && !slices.Contains(out, longer) {
				out = append(out, longer)
			}
		}
	}
	t.AllowedPrefixes = out
	t.noDestination = len(out) == 0
	return t
}

// Destinations returns the pinned addresses with the trunk's port, in the
// order to try them.
func (t Target) Destinations() []netip.AddrPort {
	out := make([]netip.AddrPort, len(t.Addresses))
	for i, a := range t.Addresses {
		out[i] = netip.AddrPortFrom(a, uint16(t.Port))
	}
	return out
}

// DestinationAllowed reports whether the E.164 number e164 ("+" and digits)
// matches the effective destination allowlist (the trunk's allowed_prefixes and
// the edge-wide list). An empty list allows any number.
func (t Target) DestinationAllowed(e164 string) bool {
	if t.noDestination {
		return false
	}
	return matchesAny(e164, t.AllowedPrefixes)
}

// CallerIDAllowed reports whether the E.164 caller id matches the trunk's
// allowed_caller_ids. An empty list allows any caller id.
func (t Target) CallerIDAllowed(e164 string) bool {
	return matchesAny(e164, t.AllowedCallerIDs)
}

// matchesAny reports whether s starts with one of prefixes; an empty list matches
// everything.
func matchesAny(s string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// Dialable reports whether the E.164 number can be written in the trunk's number format so
// that the carrier reads back the same number (sip.DialString). The destination and
// caller-id allowlists are checked on the E.164 string, so they hold for what is dialled
// only when this is true; Dial refuses any other to or from with 400 invalid_request,
// problem number_not_dialable_on_trunk (ADR 0037).
func (t Target) Dialable(e164 string) bool {
	_, ok := sip.DialString(e164, t.NumberFormat, t.CountryCode)
	return ok // guard:M40 the wire number must read back as the checked one
}

// FormatNumber writes an E.164 number the way the trunk wants it.
func (t Target) FormatNumber(e164 string) string {
	return sip.FormatNumber(e164, t.NumberFormat, t.CountryCode)
}

// ParseNumber reads a number received from the trunk into E.164.
func (t Target) ParseNumber(user string) (string, bool) {
	return sip.ParseNumber(user, t.NumberFormat, t.CountryCode)
}

// RequestURI returns sip:<user>@<host>[:port] for the trunk, with user
// already formatted (empty for no user part, as in OPTIONS and REGISTER).
// The port is left out when it is the default 5060.
func (t Target) RequestURI(user string) siplib.Uri {
	u := siplib.Uri{Scheme: "sip", User: user, Host: t.Host}
	if t.Port != DefaultPort {
		u.Port = t.Port
	}
	return u
}

// probeUser is the user part of From and Contact on requests to a trunk
// without credentials.
const probeUser = "gossip"

// accountUser is our user name at the trunk: the digest username, else
// probeUser.
func (t Target) accountUser() string {
	if t.Auth.Username != "" {
		return t.Auth.Username
	}
	return probeUser
}

// accountURI is our address of record at the trunk, sip:<user>@<host>.
func (t Target) accountURI() siplib.Uri {
	return siplib.Uri{Scheme: "sip", User: t.accountUser(), Host: t.Host}
}

// RegisterContactUser is the user part of our Contact in a REGISTER:
// register.contact_user, else the account user. Inbound INVITEs sent to the
// registered binding carry it in the Request-URI.
func (t Target) RegisterContactUser() string {
	if t.Register.ContactUser != "" {
		return t.Register.ContactUser
	}
	return t.accountUser()
}

// Limits returns the trunk's identity and ceilings for the limits package.
func (t Target) Limits() limits.Trunk {
	return limits.Trunk{Key: t.Key, MaxChannels: t.MaxChannels, CPS: t.CPS}
}
