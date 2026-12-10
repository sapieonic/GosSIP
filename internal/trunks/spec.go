package trunks

import (
	"net/netip"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

// Spec is the body of PUT /v1/trunks/{id} (api/openapi.yaml TrunkPutRequest).
// It decodes from the request JSON as is. Optional fields are pointers or nil
// slices so that defaults can be told apart from explicit values.
type Spec struct {
	Host               string        `json:"host"`
	Port               *int          `json:"port,omitempty"`
	Transport          string        `json:"transport"`
	Auth               AuthSpec      `json:"auth"`
	Register           *RegisterSpec `json:"register,omitempty"`
	NumberFormat       string        `json:"number_format"`
	CountryCode        *string       `json:"country_code,omitempty"`
	CallerIDHeader     string        `json:"caller_id_header"`
	AllowedPrefixes    []string      `json:"allowed_prefixes,omitempty"`
	AllowedCallerIDs   []string      `json:"allowed_caller_ids,omitempty"`
	InboundSourceCIDRs []string      `json:"inbound_source_cidrs,omitempty"`
	MaxChannels        int           `json:"max_channels"`
	CPS                float64       `json:"cps"`
	Codecs             []string      `json:"codecs,omitempty"`
	Options            *OptionsSpec  `json:"options,omitempty"`
}

// AuthSpec is TrunkAuthInput. Password is write-only.
type AuthSpec struct {
	Mode     string      `json:"mode"`
	Username *string     `json:"username,omitempty"`
	Password core.Secret `json:"password,omitempty"`
	Realm    *string     `json:"realm,omitempty"`
}

// RegisterSpec is TrunkRegister.
type RegisterSpec struct {
	Enabled     bool    `json:"enabled"`
	ExpiresS    *int    `json:"expires_s,omitempty"`
	ContactUser *string `json:"contact_user,omitempty"`
}

// OptionsSpec is TrunkOptions.
type OptionsSpec struct {
	Enabled   *bool `json:"enabled,omitempty"`
	IntervalS *int  `json:"interval_s,omitempty"`
}

// Auth modes.
const (
	AuthIP     = "ip"
	AuthDigest = "digest"
)

// Codec is a G.711 codec name as used by the API.
type Codec string

// Supported codecs.
const (
	CodecPCMA Codec = "pcma"
	CodecPCMU Codec = "pcmu"
)

// Defaults from the OpenAPI schema.
const (
	DefaultPort            = 5060
	DefaultCountryCode     = "91"
	DefaultRegisterExpires = 3600
	DefaultOptionsInterval = 30 * time.Second
)

// Settings is a validated Spec with every default applied. It is what the
// registry stores and what dial targets and probes are built from.
type Settings struct {
	Host               string
	Port               int
	Transport          sip.Transport
	Auth               Auth
	Register           Register
	NumberFormat       sip.NumberFormat
	CountryCode        string
	CallerIDHeader     sip.CallerIDHeader
	AllowedPrefixes    []string       // E.164 prefixes with '+'; empty means any destination
	AllowedCallerIDs   []string       // E.164 prefixes with '+'; empty means any caller id
	InboundSourceCIDRs []netip.Prefix // as given; the pinned addresses are added on top
	MaxChannels        int
	CPS                float64
	Codecs             []Codec // preference order
	Options            Options
}

// Auth holds a trunk's credentials. Password is never logged or returned.
type Auth struct {
	Mode     string // AuthIP or AuthDigest
	Username string
	Password core.Secret
	Realm    string // empty: answer challenges of any realm
}

// Digest reports whether challenges are to be answered.
func (a Auth) Digest() bool { return a.Mode == AuthDigest }

// Register holds the REGISTER settings (the refresh loop is phase 3).
type Register struct {
	Enabled     bool
	Expires     time.Duration
	ContactUser string // defaults to Auth.Username
}

// Options holds the OPTIONS probe settings.
type Options struct {
	Enabled  bool
	Interval time.Duration
}

func (s Settings) clone() Settings {
	s.AllowedPrefixes = append([]string(nil), s.AllowedPrefixes...)
	s.AllowedCallerIDs = append([]string(nil), s.AllowedCallerIDs...)
	s.InboundSourceCIDRs = append([]netip.Prefix(nil), s.InboundSourceCIDRs...)
	s.Codecs = append([]Codec(nil), s.Codecs...)
	return s
}
