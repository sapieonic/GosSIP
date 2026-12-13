package trunks

import (
	"context"
	"errors"
	"strconv"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
)

// DefaultProbeTimeout bounds one OPTIONS or REGISTER probe, digest retry
// included.
const DefaultProbeTimeout = 4 * time.Second

// errNoAddress: a Target without pinned addresses (never one from the
// registry).
var errNoAddress = errors.New("trunks: no pinned address")

// SIPStack is what SIPProber needs from the SIP stack; *sip.Stack
// implements it.
type SIPStack interface {
	Do(ctx context.Context, t sip.Transport, req *siplib.Request) (*siplib.Response, error)
	DoDigest(ctx context.Context, t sip.Transport, req *siplib.Request, res *siplib.Response, username, password string) (*siplib.Response, error)
	Contact(t sip.Transport, user string) *siplib.ContactHeader
}

var _ SIPStack = (*sip.Stack)(nil)

// SIPProber probes trunks over the edge's SIP stack: requests leave from
// the listening socket with ExternalIP in Via and Contact, and go to the
// first pinned address only (never resolved again).
type SIPProber struct {
	stack   SIPStack
	timeout time.Duration
}

var _ Prober = (*SIPProber)(nil)

// NewSIPProber returns a prober over stack. timeout ≤ 0 means
// DefaultProbeTimeout.
func NewSIPProber(stack SIPStack, timeout time.Duration) *SIPProber {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	return &SIPProber{stack: stack, timeout: timeout}
}

// Probe sends one OPTIONS or REGISTER to t and classifies the answer. A
// 401/407 is answered once with digest when the trunk has credentials and
// the challenge's realm matches the configured one (if any). OPTIONS is ok
// on any final response except 408/503 (PA-8), a challenge we do not
// answer included; REGISTER is ok on 2xx only.
func (p *SIPProber) Probe(ctx context.Context, t Target, kind ProbeKind) Outcome {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if len(t.Addresses) == 0 {
		return Outcome{Result: ResultError, Err: errNoAddress}
	}
	req := p.build(t, kind)

	start := time.Now()
	res, err := p.stack.Do(ctx, t.Transport, req)
	if err != nil {
		return failure(err)
	}
	if (res.StatusCode == 401 || res.StatusCode == 407) && t.Auth.Username != "" && !t.Auth.Password.IsZero() {
		if _, rerr := sip.CheckRealm(res, t.Auth.Realm); rerr == nil {
			start = time.Now()
			res2, err := p.stack.DoDigest(ctx, t.Transport, req, res, t.Auth.Username, t.Auth.Password.Reveal())
			if err != nil {
				return failure(err)
			}
			res = res2
		}
	}
	out := Outcome{SIPStatus: res.StatusCode, RTT: time.Since(start)}
	out.Result = classify(kind, res.StatusCode)
	return out
}

// classify maps a final status to a probe result.
func classify(kind ProbeKind, status int) ProbeResult {
	if kind == KindRegister {
		if status >= 200 && status < 300 {
			return ResultOK
		}
		return ResultRejected
	}
	if status == 408 || status == 503 {
		return ResultRejected
	}
	return ResultOK
}

// failure classifies a request that got no final response.
func failure(err error) Outcome {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, siplib.ErrTransactionTimeout) {
		return Outcome{Result: ResultTimeout, Err: err}
	}
	return Outcome{Result: ResultError, Err: err}
}

// build returns the OPTIONS or REGISTER for t, addressed to the trunk host
// and sent to the first pinned address.
func (p *SIPProber) build(t Target, kind ProbeKind) *siplib.Request {
	if kind == KindRegister {
		req, _ := NewRegisterRequest(t, p.stack.Contact(t.Transport, t.RegisterContactUser()), t.Register.Expires)
		return req // Probe checked the addresses
	}
	// From: our account at the trunk's domain. To: the trunk itself.
	req := sip.NewRequest(siplib.OPTIONS, t.RequestURI(""), t.Destinations()[0], t.Transport)
	from := &siplib.FromHeader{Address: t.accountURI(), Params: siplib.NewParams()}
	from.Params.Add("tag", core.NewSIPTag())
	req.AppendHeader(from)
	req.AppendHeader(&siplib.ToHeader{Address: siplib.Uri{Scheme: "sip", Host: t.Host}, Params: siplib.NewParams()})
	req.AppendHeader(p.stack.Contact(t.Transport, t.accountUser()))
	req.AppendHeader(siplib.NewHeader("Accept", "application/sdp"))
	req.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	return req
}

// NewRegisterRequest returns a REGISTER for t asking for expires (0
// removes the binding): Request-URI sip:<host>[:port], From and To our
// account sip:<username>@<host> (From with a fresh tag), the given Contact
// and an Expires header. It is sent to the first pinned address. sipgo adds
// Via, Call-ID, CSeq and Max-Forwards when they are missing, so a refresh
// loop sets its own Call-ID and CSeq to keep them across refreshes (RFC 3261
// §10.2.4). Shared by the one-off REGISTER probe and internal/register.
func NewRegisterRequest(t Target, contact *siplib.ContactHeader, expires time.Duration) (*siplib.Request, error) {
	if len(t.Addresses) == 0 {
		return nil, errNoAddress
	}
	aor := t.accountURI()
	req := sip.NewRequest(siplib.REGISTER, t.RequestURI(""), t.Destinations()[0], t.Transport)
	from := &siplib.FromHeader{Address: aor, Params: siplib.NewParams()}
	from.Params.Add("tag", core.NewSIPTag())
	req.AppendHeader(from)
	req.AppendHeader(&siplib.ToHeader{Address: aor, Params: siplib.NewParams()})
	req.AppendHeader(contact)
	req.AppendHeader(siplib.NewHeader("Expires", strconv.Itoa(int(expires/time.Second))))
	req.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	return req, nil
}
