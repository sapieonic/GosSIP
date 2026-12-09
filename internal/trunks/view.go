package trunks

import (
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

// Trunk is the read view of a trunk, shaped like api/openapi.yaml Trunk so
// it can be encoded as the response body. It carries no password.
type Trunk struct {
	ID                 string             `json:"id"`
	Consumer           core.ConsumerID    `json:"consumer"`
	Host               string             `json:"host"`
	Port               int                `json:"port"`
	Transport          string             `json:"transport"`
	ResolvedAddresses  []string           `json:"resolved_addresses"`
	Auth               AuthView           `json:"auth"`
	Register           RegisterView       `json:"register"`
	NumberFormat       sip.NumberFormat   `json:"number_format"`
	CountryCode        string             `json:"country_code"`
	CallerIDHeader     sip.CallerIDHeader `json:"caller_id_header"`
	AllowedPrefixes    []string           `json:"allowed_prefixes"`
	AllowedCallerIDs   []string           `json:"allowed_caller_ids"`
	InboundSourceCIDRs []string           `json:"inbound_source_cidrs"`
	MaxChannels        int                `json:"max_channels"`
	CPS                float64            `json:"cps"`
	Codecs             []Codec            `json:"codecs"`
	Options            OptionsView        `json:"options"`
	State              State              `json:"state"`
	OptionsStatus      OptionsStatus      `json:"options_status"`
	Registration       RegistrationView   `json:"registration"`
	ActiveChannels     int                `json:"active_channels"`
	CreatedAt          Timestamp          `json:"created_at"`
	UpdatedAt          Timestamp          `json:"updated_at"`
}

// Key returns the trunk's registry key.
func (t Trunk) Key() core.TrunkKey { return core.TrunkKey{Consumer: t.Consumer, ID: t.ID} }

// AuthView is TrunkAuth: the password is only reported as set or not.
type AuthView struct {
	Mode        string  `json:"mode"`
	Username    *string `json:"username"`
	Realm       *string `json:"realm"`
	PasswordSet bool    `json:"password_set"`
}

// RegisterView is Trunk.register.
type RegisterView struct {
	Enabled     bool    `json:"enabled"`
	ExpiresS    int     `json:"expires_s"`
	ContactUser *string `json:"contact_user"`
}

// OptionsView is Trunk.options.
type OptionsView struct {
	Enabled   bool `json:"enabled"`
	IntervalS int  `json:"interval_s"`
}

// OptionsStatus is TrunkOptionsStatus.
type OptionsStatus struct {
	LastCheckedAt       *Timestamp   `json:"last_checked_at"`
	LastResult          *ProbeResult `json:"last_result"`
	LastSIPStatus       *int         `json:"last_sip_status"`
	ConsecutiveFailures int          `json:"consecutive_failures"`
	RTTMs               *int         `json:"rtt_ms"`
}

// RegistrationView is TrunkRegistrationStatus.
type RegistrationView struct {
	State         RegistrationState `json:"state"`
	ExpiresAt     *Timestamp        `json:"expires_at"`
	LastSIPStatus *int              `json:"last_sip_status"`
	LastError     *string           `json:"last_error"`
}

// CheckResult is TrunkCheckResult, the body of POST /v1/trunks/{id}/check.
type CheckResult struct {
	TrunkID    string      `json:"trunk_id"`
	Kind       ProbeKind   `json:"kind"`
	Result     ProbeResult `json:"result"`
	SIPStatus  *int        `json:"sip_status"`
	RTTMs      *int        `json:"rtt_ms"`
	CheckedAt  Timestamp   `json:"checked_at"`
	TrunkState State       `json:"trunk_state"`
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func rttMs(o Outcome) *int {
	if o.SIPStatus == 0 {
		return nil
	}
	ms := int(o.RTT / time.Millisecond)
	return &ms
}

// view builds the read view of r. Called with the registry lock held.
func (r *record) view(active int) Trunk {
	s := r.settings
	t := Trunk{
		ID:                 r.key.ID,
		Consumer:           r.key.Consumer,
		Host:               s.Host,
		Port:               s.Port,
		Transport:          s.Transport.Network(),
		ResolvedAddresses:  make([]string, len(r.addrs)),
		NumberFormat:       s.NumberFormat,
		CountryCode:        s.CountryCode,
		CallerIDHeader:     s.CallerIDHeader,
		AllowedPrefixes:    append([]string{}, s.AllowedPrefixes...),
		AllowedCallerIDs:   append([]string{}, s.AllowedCallerIDs...),
		InboundSourceCIDRs: make([]string, 0, len(s.InboundSourceCIDRs)),
		MaxChannels:        s.MaxChannels,
		CPS:                s.CPS,
		Codecs:             append([]Codec{}, s.Codecs...),
		Options:            OptionsView{Enabled: s.Options.Enabled, IntervalS: int(s.Options.Interval / time.Second)},
		State:              r.health.State,
		ActiveChannels:     active,
		CreatedAt:          Timestamp(r.created),
		UpdatedAt:          Timestamp(r.updated),
		Auth: AuthView{
			Mode:        s.Auth.Mode,
			Username:    strPtr(s.Auth.Username),
			Realm:       strPtr(s.Auth.Realm),
			PasswordSet: !s.Auth.Password.IsZero(),
		},
		Register: RegisterView{
			Enabled:     s.Register.Enabled,
			ExpiresS:    int(s.Register.Expires / time.Second),
			ContactUser: strPtr(s.Register.ContactUser),
		},
		Registration: RegistrationView{
			State:         r.registration.State,
			ExpiresAt:     nullableTime(r.registration.ExpiresAt),
			LastSIPStatus: nullableInt(r.registration.LastSIPStatus),
			LastError:     strPtr(r.registration.LastError),
		},
	}
	for i, a := range r.addrs {
		t.ResolvedAddresses[i] = a.String()
	}
	if len(s.InboundSourceCIDRs) == 0 {
		// The default: the pinned addresses of host.
		for _, a := range r.addrs {
			t.InboundSourceCIDRs = append(t.InboundSourceCIDRs, a.String()+"/32")
		}
	} else {
		for _, p := range s.InboundSourceCIDRs {
			t.InboundSourceCIDRs = append(t.InboundSourceCIDRs, p.String())
		}
	}
	h := r.health
	t.OptionsStatus = OptionsStatus{
		LastCheckedAt:       nullableTime(h.LastCheckedAt),
		LastSIPStatus:       nullableInt(h.LastSIPStatus),
		ConsecutiveFailures: h.ConsecutiveFailures,
	}
	if h.LastResult != "" {
		res := h.LastResult
		t.OptionsStatus.LastResult = &res
		t.OptionsStatus.RTTMs = rttMs(Outcome{SIPStatus: h.LastSIPStatus, RTT: h.RTT})
	}
	return t
}
