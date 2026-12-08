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

	NumberFormat    sip.NumberFormat
	CountryCode     string
	CallerIDHeader  sip.CallerIDHeader
	AllowedPrefixes []string
	Codecs          []Codec // preference order

	MaxChannels int
	CPS         float64
	// Generation changes on every PUT of the trunk.
	Generation uint64
}

func (r *record) target() Target {
	s := r.settings.clone()
	return Target{
		Key:             r.key,
		Host:            s.Host,
		Addresses:       slices.Clone(r.addrs),
		Port:            s.Port,
		Transport:       s.Transport,
		Auth:            s.Auth,
		Register:        s.Register,
		NumberFormat:    s.NumberFormat,
		CountryCode:     s.CountryCode,
		CallerIDHeader:  s.CallerIDHeader,
		AllowedPrefixes: s.AllowedPrefixes,
		Codecs:          s.Codecs,
		MaxChannels:     s.MaxChannels,
		CPS:             s.CPS,
		Generation:      r.gen,
	}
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
// matches the trunk's allowed_prefixes. An empty list allows any number.
func (t Target) DestinationAllowed(e164 string) bool {
	if len(t.AllowedPrefixes) == 0 {
		return true
	}
	for _, p := range t.AllowedPrefixes {
		if strings.HasPrefix(e164, p) {
			return true
		}
	}
	return false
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
