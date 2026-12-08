package simtrunk

import (
	"net/netip"
	"strings"
	"time"
)

// Profile is a named bundle of trunk behaviour that approximates one trunk
// shape, so that end-to-end tests can exercise the shape's signalling.
//
// Profiles are data: Options and Script templates. They are approximations
// written from general SIP practice and the phase-0 spike questions, NOT a
// record of any real provider's behaviour. Each value that a real provider
// decides (realm, expiries, refresher, causes, headers) is one of the
// questions in docs/spike-checklist.md; when the spike answers it, change the
// profile to match and say so in its Description.
type Profile struct {
	// Name identifies the profile in logs and test names.
	Name string
	// Description says what the profile approximates and what is assumed.
	Description string

	// Challenge, when set, challenges every new INVITE. WithCredentials
	// fills its Username and Password.
	Challenge *Challenge
	// Registrar, when set, makes the trunk a registrar. WithCredentials
	// fills its Users.
	Registrar *Registrar
	// StrictSource makes the trunk drop requests from any address other
	// than the peers given to TrunkOptions (IP authentication).
	StrictSource bool

	// Codec is the audio codec policy of every call (answers and offers).
	Codec Codec
	// SessionTimer is the RFC 4028 behaviour of every call (nil: none).
	SessionTimer *SessionTimer
	// Progress are the provisional responses before every final response.
	Progress []Provisional
	// RequireHeaders and MissingHeader: see Script.
	RequireHeaders []string
	MissingHeader  Final

	// BusyFinal and NoAnswerFinal are the final responses of Busy and
	// NoAnswer. A Code of 0 in NoAnswerFinal rings until cancelled.
	BusyFinal, NoAnswerFinal Final
	// ByeQ850 is the Q.850 cause in the Reason of the far end's BYE
	// (0: no Reason header).
	ByeQ850 int

	// OverloadOptionsCode is the OPTIONS status while the trunk is
	// overloaded (see Overload). 0 means the profile never reports overload.
	OverloadOptionsCode int

	// CallerHeaders are added to the INVITEs the trunk places (Dial).
	// "{caller}" in a value is replaced by the calling number as sent and
	// "{host}" by the trunk's IP.
	CallerHeaders []Header
}

// ProfileAggregatorDigest approximates an Indian aggregator trunk with digest
// authentication, such as VoBiz (deploy/trunks/vobiz-digest.json): INVITEs
// challenged with 407 Proxy-Authenticate, REGISTER required (401, Min-Expires
// 120), PCMA only, telephone-event 101 in its offers, P-Asserted-Identity
// required on INVITEs (403 without), 180 then 200, session timers with the
// caller (refresher=uac) refreshing, failures without a Reason header, and
// calls delivered to the registered Contact with P-Asserted-Identity.
//
// Every value is an assumption to confirm in the phase-0 spike.
var ProfileAggregatorDigest = Profile{
	Name: "aggregator-digest",
	Description: "Approximation of a digest-authenticated aggregator trunk (VoBiz shape). " +
		"Not real provider behaviour: realm, expiries, headers and causes are spike questions.",
	Challenge: &Challenge{Code: 407, Realm: "aggregator.simtrunk.invalid"},
	Registrar: &Registrar{
		Realm: "aggregator.simtrunk.invalid", Challenge: 401,
		MinExpires: 120, MaxExpires: 3600,
	},
	Codec:          CodecPCMA,
	SessionTimer:   &SessionTimer{Expires: 1800, Refresher: RefresherPeer},
	Progress:       []Provisional{{Code: 180}},
	RequireHeaders: []string{"P-Asserted-Identity"},
	MissingHeader:  Final{Code: 403},
	BusyFinal:      Final{Code: 486, After: 200 * time.Millisecond},
	NoAnswerFinal:  Final{Code: 480, After: 300 * time.Millisecond},
	CallerHeaders:  []Header{{Name: "P-Asserted-Identity", Value: "<sip:{caller}@{host}>"}},
}

// ProfileTelcoIPAuth approximates a direct Indian telco SIP trunk with IP
// authentication (deploy/trunks/telco-ip-auth.json): no digest, requests only
// from the allowed peer (anything else dropped), PCMA then PCMU, 183 with SDP
// (early media) before the 200, session timers with the trunk refreshing
// (refresher=uas) and Min-SE 90, "Reason: Q.850" on every scripted failure
// and on its BYE, 503 to OPTIONS while overloaded, and calls placed with
// P-Asserted-Identity.
//
// Every value is an assumption to confirm in the phase-0 spike.
var ProfileTelcoIPAuth = Profile{
	Name: "telco-ip-auth",
	Description: "Approximation of a carrier SBC with IP authentication (direct telco shape). " +
		"Not real provider behaviour: timers, causes and headers are spike questions.",
	StrictSource:        true,
	Codec:               CodecAuto,
	SessionTimer:        &SessionTimer{Expires: 1800, MinSE: 90, Refresher: RefresherTrunk},
	Progress:            []Provisional{{Code: 183, SDP: true}},
	BusyFinal:           Final{Code: 486, Q850: 17, After: 200 * time.Millisecond},
	NoAnswerFinal:       Final{Code: 480, Q850: 19, After: 300 * time.Millisecond},
	ByeQ850:             16,
	OverloadOptionsCode: 503,
	CallerHeaders:       []Header{{Name: "P-Asserted-Identity", Value: "<sip:{caller}@{host}>"}},
}

// WithCredentials returns a copy of p whose INVITE challenge and registrar
// accept this username and password.
func (p Profile) WithCredentials(username, password string) Profile {
	if p.Challenge != nil {
		ch := *p.Challenge
		ch.Username, ch.Password = username, password
		p.Challenge = &ch
	}
	if p.Registrar != nil {
		r := *p.Registrar
		r.Users = map[string]string{username: password}
		p.Registrar = &r
	}
	return p
}

// TrunkOptions returns Options for a trunk on ip that behaves like the
// profile. With StrictSource, peers are the only allowed sources (pass the
// service's address). Numbers without a script are answered (Answer(0)).
func (p Profile) TrunkOptions(ip string, peers ...netip.Prefix) Options {
	def := p.Answer(0)
	o := Options{IP: ip, DefaultScript: &def}
	if p.Registrar != nil {
		r := *p.Registrar
		o.Registrar = &r
	}
	if p.StrictSource {
		o.AllowedSources = append([]netip.Prefix(nil), peers...)
	}
	return o
}

// Script returns a script with the profile's admission, codec and session
// timer settings, its Progress, and this final response.
func (p Profile) Script(name string, final Final) Script {
	s := Script{
		Name:           p.Name + "/" + name,
		Codec:          p.Codec,
		RequireHeaders: append([]string(nil), p.RequireHeaders...),
		MissingHeader:  p.MissingHeader,
		Provisionals:   append([]Provisional(nil), p.Progress...),
		Final:          final,
	}
	if p.Challenge != nil {
		ch := *p.Challenge
		s.Challenge = &ch
	}
	if p.SessionTimer != nil {
		st := *p.SessionTimer
		s.SessionTimer = &st
	}
	return s
}

// Answer returns a script that sends the profile's progress and answers
// after the delay.
func (p Profile) Answer(after time.Duration) Script {
	return p.Script("answer", Final{Code: 200, After: after})
}

// Busy returns a script that rejects with the profile's busy response.
func (p Profile) Busy() Script { return p.Script("busy", p.BusyFinal) }

// NoAnswer returns a script that ends with the profile's no-answer response.
func (p Profile) NoAnswer() Script { return p.Script("no-answer", p.NoAnswerFinal) }

// FarEndBye returns a script that answers after answerAfter and hangs up
// byeAfter later with the profile's BYE.
func (p Profile) FarEndBye(answerAfter, byeAfter time.Duration) Script {
	s := p.Script("far-end-bye", Final{Code: 200, After: answerAfter})
	s.ByeAfter, s.ByeQ850 = byeAfter, p.ByeQ850
	return s
}

// Dial returns DialOptions for a call the profile's trunk places towards
// target: the caller headers, codec and session timer of the profile.
// from and to are the numbers exactly as the trunk sends them.
func (p Profile) Dial(tr *Trunk, target, to, from string) DialOptions {
	s := p.Script("dial", Final{})
	o := DialOptions{Target: target, To: to, From: from, Script: s}
	r := strings.NewReplacer("{caller}", from, "{host}", tr.IP().String())
	for _, h := range p.CallerHeaders {
		o.Headers = append(o.Headers, Header{Name: h.Name, Value: r.Replace(h.Value)})
	}
	return o
}

// Overload makes tr answer OPTIONS like the profile does while overloaded,
// or restores 200 when on is false. It does nothing for a profile without
// an OverloadOptionsCode.
func (p Profile) Overload(tr *Trunk, on bool) {
	switch {
	case p.OverloadOptionsCode == 0:
	case on:
		tr.SetOptionsCode(p.OverloadOptionsCode)
	default:
		tr.SetOptionsCode(0)
	}
}
