package trunks

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// DefaultProbeTimeout bounds one OPTIONS or REGISTER probe, digest retry
// included.
const DefaultProbeTimeout = 4 * time.Second

// SIPStack is what SIPProber needs from the SIP stack; *sip.Stack
// implements it.
type SIPStack interface {
	Client(t sip.Transport) *sipgo.Client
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

// probeUser is the user part of From and Contact on an OPTIONS from a trunk
// without credentials.
const probeUser = "gossip"

// Probe sends one OPTIONS or REGISTER to t and classifies the answer. A
// 401/407 is answered once with digest when the trunk has credentials and
// the challenge's realm matches the configured one (if any). OPTIONS is ok
// on any final response except 408/503 (PA-8), a challenge we do not
// answer included; REGISTER is ok on 2xx only.
func (p *SIPProber) Probe(ctx context.Context, t Target, kind ProbeKind) Outcome {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if len(t.Addresses) == 0 {
		return Outcome{Result: ResultError, Err: errors.New("trunks: no pinned address")}
	}
	cli := p.stack.Client(t.Transport)
	if cli == nil {
		return Outcome{Result: ResultError, Err: fmt.Errorf("trunks: no client for transport %q", t.Transport)}
	}
	req := p.build(t, kind)

	start := time.Now()
	res, err := cli.Do(ctx, req)
	if err != nil {
		return failure(err)
	}
	if (res.StatusCode == 401 || res.StatusCode == 407) && t.Auth.Username != "" && !t.Auth.Password.IsZero() {
		if _, rerr := sip.CheckRealm(res, t.Auth.Realm); rerr == nil {
			start = time.Now()
			res2, err := cli.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{
				Username: t.Auth.Username,
				Password: t.Auth.Password.Reveal(),
			})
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
	dest := netip.AddrPortFrom(t.Addresses[0], uint16(t.Port))
	user := t.Auth.Username
	if user == "" {
		user = probeUser
	}
	method := siplib.OPTIONS
	contactUser := user
	if kind == KindRegister {
		method = siplib.REGISTER
		if t.Register.ContactUser != "" {
			contactUser = t.Register.ContactUser
		}
	}
	// From: our account at the trunk's domain. To: the same address of
	// record for REGISTER, the trunk itself for OPTIONS.
	aor := siplib.Uri{Scheme: "sip", User: user, Host: t.Host}
	req := sip.NewRequest(method, t.RequestURI(""), dest, t.Transport)
	from := &siplib.FromHeader{Address: aor, Params: siplib.NewParams()}
	from.Params.Add("tag", siplib.GenerateTagN(16))
	req.AppendHeader(from)
	to := &siplib.ToHeader{Address: siplib.Uri{Scheme: "sip", Host: t.Host}, Params: siplib.NewParams()}
	if kind == KindRegister {
		to.Address = aor
	}
	req.AppendHeader(to)
	req.AppendHeader(p.stack.Contact(t.Transport, contactUser))
	if kind == KindRegister {
		req.AppendHeader(siplib.NewHeader("Expires", strconv.Itoa(int(t.Register.Expires/time.Second))))
	} else {
		req.AppendHeader(siplib.NewHeader("Accept", "application/sdp"))
	}
	req.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	return req
}
