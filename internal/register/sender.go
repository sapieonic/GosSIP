package register

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/trunks"
)

// DefaultAttemptTimeout bounds one REGISTER attempt, digest retry included.
const DefaultAttemptTimeout = 8 * time.Second

// Binding is the registration a loop maintains: the trunk it registers with
// and the Call-ID, From tag and CSeq kept across refreshes. A Sender updates
// CSeq; nothing else changes after NewBinding.
type Binding struct {
	Target  trunks.Target
	CallID  string
	FromTag string
	CSeq    uint32 // of the last request sent

	// The last challenge answered successfully, reused for the removal
	// (Expires: 0) so that it needs no round trip: after a trunk DELETE the
	// registrar's address has left the source filter, and its challenge
	// would be dropped.
	chal     *digest.Challenge
	chalCode int // 401 or 407
	nc       int
}

// NewBinding starts a binding for t with a fresh Call-ID and From tag.
func NewBinding(t trunks.Target) *Binding {
	return &Binding{Target: t, CallID: rand.Text(), FromTag: rand.Text()[:16]}
}

// Result is the outcome of one REGISTER attempt.
type Result struct {
	// Status is the final status, 0 when none arrived.
	Status int
	// Granted is the expiry the registrar granted to our Contact (2xx); 0
	// when it granted expires=0, which removes the binding.
	Granted time.Duration
	// MinExpires is the Min-Expires of a 423.
	MinExpires time.Duration
	// RetryAfter is the response's Retry-After, 0 when none.
	RetryAfter time.Duration
	// AuthFailed: credentials were refused (a second challenge, 403), the
	// challenge named a foreign realm, or we had no credentials.
	AuthFailed bool
	// Timeout: no final response in time.
	Timeout bool
	// Err describes a failure without a final response, or an auth failure.
	Err error
}

// OK reports a 2xx.
func (r Result) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Sender sends one REGISTER for b asking for expires (0 removes the
// binding). SIPSender is the real one.
type Sender interface {
	Send(ctx context.Context, b *Binding, expires time.Duration) Result
}

// SIPSender sends REGISTER over the edge's SIP stack, to the trunk's first
// pinned address, with ExternalIP in Via and Contact.
type SIPSender struct {
	stack   trunks.SIPStack
	timeout time.Duration
}

var _ Sender = (*SIPSender)(nil)

// NewSIPSender returns a sender over stack (a *sip.Stack). timeout ≤ 0
// means DefaultAttemptTimeout.
func NewSIPSender(stack trunks.SIPStack, timeout time.Duration) *SIPSender {
	if timeout <= 0 {
		timeout = DefaultAttemptTimeout
	}
	return &SIPSender{stack: stack, timeout: timeout}
}

// Send implements Sender.
func (s *SIPSender) Send(ctx context.Context, b *Binding, expires time.Duration) Result {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	t := b.Target
	cli := s.stack.Client(t.Transport)
	if cli == nil {
		return Result{Err: fmt.Errorf("register: no client for transport %q", t.Transport)}
	}
	contact := s.stack.Contact(t.Transport, t.RegisterContactUser())
	req, err := trunks.NewRegisterRequest(t, contact, expires)
	if err != nil {
		return Result{Err: err}
	}
	req.From().Params.Add("tag", b.FromTag)
	cid := siplib.CallIDHeader(b.CallID)
	req.AppendHeader(&cid)
	b.CSeq++
	req.AppendHeader(&siplib.CSeqHeader{SeqNo: b.CSeq, MethodName: siplib.REGISTER})
	defer func() { b.CSeq = req.CSeq().SeqNo }() // the digest retry increments it
	if expires == 0 {
		b.authorize(req)
	}

	res, err := cli.Do(ctx, req)
	if err != nil {
		return failure(err)
	}
	if res.StatusCode == 401 || res.StatusCode == 407 {
		chal, _ := sip.Challenge(res)
		code := res.StatusCode
		if t.Auth.Username == "" || t.Auth.Password.IsZero() {
			return Result{Status: res.StatusCode, AuthFailed: true, Err: errors.New("challenged, no credentials")}
		}
		if _, err := sip.CheckRealm(res, t.Auth.Realm); err != nil {
			return Result{Status: res.StatusCode, AuthFailed: true, Err: err}
		}
		res, err = cli.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{
			Username: t.Auth.Username,
			Password: t.Auth.Password.Reveal(),
		})
		if err != nil {
			return failure(err)
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 && chal != nil {
			b.chal, b.chalCode, b.nc = chal, code, 1
		}
	}
	return parseResponse(res, contact.Address, expires)
}

// authorize adds credentials for the last challenge answered, if any. A
// registrar that no longer accepts them challenges again, which Send
// answers as usual.
func (b *Binding) authorize(req *siplib.Request) {
	t := b.Target
	if b.chal == nil || t.Auth.Username == "" || t.Auth.Password.IsZero() {
		return
	}
	b.nc++
	cred, err := digest.Digest(b.chal, digest.Options{
		Method:   req.Method.String(),
		URI:      req.Recipient.Addr(),
		Username: t.Auth.Username,
		Password: t.Auth.Password.Reveal(),
		Count:    b.nc,
	})
	if err != nil {
		return
	}
	name := "Authorization"
	if b.chalCode == 407 {
		name = "Proxy-Authorization"
	}
	req.AppendHeader(siplib.NewHeader(name, cred.String()))
}

func failure(err error) Result {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, siplib.ErrTransactionTimeout) {
		return Result{Timeout: true, Err: errors.New("no response")}
	}
	return Result{Err: err}
}

// parseResponse reads a final response to a REGISTER for contact that asked
// for requested.
func parseResponse(res *siplib.Response, contact siplib.Uri, requested time.Duration) Result {
	r := Result{Status: res.StatusCode}
	if d, ok := sip.RetryAfterFromMessage(res); ok {
		r.RetryAfter = d
	}
	switch {
	case r.OK():
		r.Granted = granted(res, contact, requested)
	case res.StatusCode == 423:
		if h := res.GetHeader("Min-Expires"); h != nil {
			if d, ok := seconds(h.Value()); ok && d > 0 {
				r.MinExpires = d
			}
		}
	case res.StatusCode == 401 || res.StatusCode == 407 || res.StatusCode == 403:
		r.AuthFailed = true
		r.Err = fmt.Errorf("credentials refused (%d)", res.StatusCode)
	}
	return r
}

// granted returns the expiry granted to our contact: its expires parameter
// in the 200's Contact list, else the Expires header, else what we asked
// for (RFC 3261 §10.2.4).
func granted(res *siplib.Response, contact siplib.Uri, requested time.Duration) time.Duration {
	for _, h := range res.GetHeaders("Contact") {
		ch, ok := h.(*siplib.ContactHeader)
		if !ok || !sameContact(ch.Address, contact) {
			continue
		}
		if v, ok := ch.Params.Get("expires"); ok {
			if d, ok := seconds(v); ok {
				return d
			}
		}
	}
	if h := res.GetHeader("Expires"); h != nil {
		if d, ok := seconds(h.Value()); ok {
			return d
		}
	}
	return requested
}

// maxDelta caps delta-seconds values read from responses (RFC 3261 allows
// up to 2^32-1; we never need more than a day).
const maxDelta = 2 << 30

// seconds parses a delta-seconds value, capped at maxDelta seconds.
func seconds(v string) (time.Duration, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(min(n, maxDelta)) * time.Second, true
}

func sameContact(a, b siplib.Uri) bool {
	port := func(u siplib.Uri) int {
		if u.Port == 0 {
			return 5060
		}
		return u.Port
	}
	return a.User == b.User && strings.EqualFold(a.Host, b.Host) && port(a) == port(b)
}
