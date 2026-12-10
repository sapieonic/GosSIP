package simtrunk

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// DialOptions describes a call the trunk places towards the service.
type DialOptions struct {
	// Target is the service's "ip:port".
	Target string
	// Transport is "UDP" (default) or "TCP". Over TCP the trunk opens a new
	// connection from its IP.
	Transport string
	// To is the called number (the user part of the Request-URI and To).
	To string
	// From is the calling number (default "simtrunk").
	From string
	// RequestURIHost overrides the Request-URI and To host (default: the
	// target IP).
	RequestURIHost string
	// RequestURIUser overrides the Request-URI user only (default: To).
	// A registrar-style trunk sends calls to the registered Contact, whose
	// user is the account, while To carries the dialled number.
	RequestURIUser string
	// Script supplies Codec, Media, InDialog, SessionTimer, ByeAfter and
	// ReinviteResponse for the call.
	Script Script
	// NoSDP sends the INVITE without an offer (the offer comes in the 2xx
	// and the trunk answers in the ACK).
	NoSDP bool
	// Supported100rel adds "Supported: 100rel".
	Supported100rel bool
	// Headers are added verbatim to the INVITE.
	Headers []Header
}

// Dial sends an INVITE and returns at once. Follow the call with the Call
// accessors (WaitState, WaitMessage), and end it with Cancel or Bye.
// Responses are handled as they arrive: 18x with SDP start early media, a
// reliable 18x is PRACKed, a 2xx is ACKed (each retransmission too) and
// starts media and the in-call script.
func (t *Trunk) Dial(ctx context.Context, o DialOptions) (*Call, error) {
	transport := strings.ToUpper(o.Transport)
	if transport == "" {
		transport = "UDP"
	}
	cli := t.client(transport)
	if cli == nil {
		return nil, fmt.Errorf("simtrunk: %s is disabled", transport)
	}
	target, err := netip.ParseAddrPort(o.Target)
	if err != nil {
		return nil, fmt.Errorf("simtrunk: target: %w", err)
	}
	if transport == "TCP" {
		if err := t.dialTCP(ctx, target); err != nil {
			return nil, err
		}
	}
	from := o.From
	if from == "" {
		from = "simtrunk"
	}
	host := o.RequestURIHost
	if host == "" {
		host = target.Addr().String()
	}
	ruriUser := o.RequestURIUser
	if ruriUser == "" {
		ruriUser = o.To
	}
	ruri := sip.Uri{Scheme: "sip", User: ruriUser, Host: host, Port: int(target.Port())}
	if transport == "TCP" {
		ruri.UriParams = sip.NewParams()
		ruri.UriParams.Add("transport", "tcp")
	}

	c := newCall(t, sip.GenerateTagN(20)+"@"+t.ip.String(), Outgoing, o.Script)
	c.transport = transport
	c.source = target.String()
	c.localTag = sip.GenerateTagN(12)
	c.from = sip.Uri{Scheme: "sip", User: from, Host: t.ip.String()}
	c.to = sip.Uri{Scheme: "sip", User: o.To, Host: host}
	c.remoteTarget = ruri
	c.st.From, c.st.To = from, o.To
	c.st.Transport, c.st.Remote = transport, target.String()
	if err := c.ensureMedia(); err != nil {
		return nil, err
	}
	c.prepareLocalSDP(sdpInfo{}, false)

	req := sip.NewRequest(sip.INVITE, ruri)
	req.SetTransport(transport)
	req.SetDestination(target.String())
	fromH := &sip.FromHeader{Address: c.from, Params: sip.NewParams()}
	fromH.Params.Add("tag", c.localTag)
	toH := &sip.ToHeader{Address: c.to, Params: sip.NewParams()}
	callID := sip.CallIDHeader(c.ID)
	maxFwd := sip.MaxForwardsHeader(70)
	contact := t.contact(transport)
	c.cseq++
	c.inviteCSeq = c.cseq
	req.AppendHeader(fromH)
	req.AppendHeader(toH)
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: c.inviteCSeq, MethodName: sip.INVITE})
	req.AppendHeader(&maxFwd)
	req.AppendHeader(&contact)
	req.AppendHeader(sip.NewHeader("User-Agent", t.opts.UserAgent))
	req.AppendHeader(sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, OPTIONS, UPDATE, PRACK, INFO"))
	var supported []string
	if o.Supported100rel {
		supported = append(supported, "100rel")
	}
	if st := o.Script.SessionTimer; st != nil {
		supported = append(supported, "timer")
		se := st.Expires
		if se == 0 {
			se = 1800
		}
		v := strconv.Itoa(se)
		switch st.Refresher {
		case RefresherTrunk:
			v += ";refresher=uac"
		case RefresherPeer:
			v += ";refresher=uas"
		}
		req.AppendHeader(sip.NewHeader("Session-Expires", v))
		if st.MinSE > 0 {
			req.AppendHeader(sip.NewHeader("Min-SE", strconv.Itoa(st.MinSE)))
		}
	}
	if len(supported) > 0 {
		req.AppendHeader(sip.NewHeader("Supported", strings.Join(supported, ", ")))
	}
	addHeaders(req, o.Headers)
	if !o.NoSDP {
		body := c.localSDP()
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody(body)
		c.st.LocalSDP = string(body)
	}
	c.invite = req
	t.addCall(c)

	tx, err := cli.TransactionRequest(c.ctx, req)
	if err != nil {
		c.addError(err)
		c.markEnded("trunk", "")
		return c, err
	}
	tx.OnRetransmission(func(res *sip.Response) {
		if res.IsSuccess() {
			c.sendAck(c.inviteCSeq, c.ackBody())
		}
	})
	go c.uacLoop(tx)
	return c, nil
}

// dialTCP opens a connection to the target from the trunk's IP and hands it
// to sipgo, so the INVITE and everything after it use that connection.
func (t *Trunk) dialTCP(ctx context.Context, target netip.AddrPort) error {
	if _, err := t.ua.TransportLayer().GetConnection("tcp", target.String()); err == nil {
		return nil // already connected
	}
	d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(t.ip, 0)), Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp4", target.String())
	if err != nil {
		return fmt.Errorf("simtrunk: dial %s: %w", target, err)
	}
	if err := t.tcpLis.inject(t.wrapTCP(conn)); err != nil {
		_ = conn.Close()
		return err
	}
	return nil
}

// ackBody is the SDP answer for the ACK of a late-offer INVITE.
func (c *Call) ackBody() []byte {
	c.mu.Lock()
	late := c.invite != nil && len(c.invite.Body()) == 0
	c.mu.Unlock()
	if !late {
		return nil
	}
	return c.localSDP()
}

func (c *Call) uacLoop(tx sip.ClientTransaction) {
	defer tx.Terminate()
	for {
		select {
		case res := <-tx.Responses():
			c.onUACResponse(res)
			if !res.IsProvisional() && !res.IsSuccess() {
				return
			}
		case <-tx.Done():
			st := c.State()
			if st.FinalCode == 0 {
				c.addError(fmt.Errorf("INVITE: %w", tx.Err()))
				c.markEnded("trunk", "")
			}
			return
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Call) onUACResponse(res *sip.Response) {
	code := res.StatusCode
	if code < 200 {
		c.update(func(st *CallState) { st.Provisionals = append(st.Provisionals, code) })
		if code == 100 {
			return
		}
		c.learnDialog(res)
		if len(res.Body()) > 0 {
			c.update(func(st *CallState) { st.RemoteSDP = string(res.Body()) })
			c.startMediaFrom(res.Body())
		}
		if hasToken(res, "Require", "100rel") {
			go c.sendPRACK(res)
		}
		return
	}
	if code >= 300 {
		reason := ""
		if h := firstHeader(res, "Reason"); h != nil {
			reason = h.Value()
		}
		retry := ""
		if h := firstHeader(res, "Retry-After"); h != nil {
			retry = h.Value()
		}
		c.update(func(st *CallState) { st.FinalCode, st.FinalRetryAfter = code, retry })
		c.markEnded("peer", reason)
		return
	}
	c.mu.Lock()
	dup := c.st.Answered
	c.mu.Unlock()
	if dup {
		c.sendAck(c.inviteCSeq, c.ackBody())
		return
	}
	c.learnDialog(res)
	now := time.Now()
	c.update(func(st *CallState) {
		st.FinalCode = code
		st.Answered = true
		st.AnsweredAt = now
		st.Acked = true
		if len(res.Body()) > 0 {
			st.RemoteSDP = string(res.Body())
		}
	})
	c.signal(c.answered)
	late := c.ackBody()
	if late != nil {
		c.update(func(st *CallState) { st.LocalSDP = string(late) })
	}
	c.sendAck(c.inviteCSeq, late)
	if len(res.Body()) > 0 {
		c.startMediaFrom(res.Body())
	}
	if c.State().Canceled {
		// The 2xx crossed our CANCEL: end the call.
		go c.byeNow(0)
		return
	}
	se, refresher, ok := sessionExpires(res)
	if !ok {
		se = 0
	}
	go c.runInCall(now, se, refresher == "uac")
}

// learnDialog records the remote tag and target from a response.
func (c *Call) learnDialog(res *sip.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if to := res.To(); to != nil {
		if tag, ok := to.Params.Get("tag"); ok {
			c.remoteTag = tag
		}
	}
	if ct := res.Contact(); ct != nil {
		c.remoteTarget = ct.Address
	}
}

func (c *Call) sendPRACK(res *sip.Response) {
	rseq := firstHeader(res, "RSeq")
	if rseq == nil {
		c.addError(errors.New("reliable provisional without RSeq"))
		return
	}
	req := c.newRequest(sip.PRACK)
	req.AppendHeader(sip.NewHeader("RAck", fmt.Sprintf("%s %d INVITE", strings.TrimSpace(rseq.Value()), c.inviteCSeq)))
	ctx, cancel := context.WithTimeout(c.ctx, 64*sip.T1)
	defer cancel()
	if _, err := c.sendRequest(ctx, req); err != nil {
		c.addError(err)
		return
	}
	c.update(func(st *CallState) { st.PRACKs++ })
}

// Cancel sends CANCEL for an outgoing call that has no final response yet
// and waits for the response to the CANCEL. The 487 that follows is
// recorded as the call's final code.
func (c *Call) Cancel(ctx context.Context) error {
	if c.Direction != Outgoing {
		return errors.New("simtrunk: Cancel needs an outgoing call")
	}
	c.mu.Lock()
	inv := c.invite
	final := c.st.FinalCode
	c.mu.Unlock()
	if final != 0 {
		return fmt.Errorf("simtrunk: call already has final response %d", final)
	}
	via := inv.Via()
	if via == nil {
		return errors.New("simtrunk: INVITE has no Via")
	}
	cancel := sip.NewRequest(sip.CANCEL, inv.Recipient)
	cancel.SetTransport(inv.Transport())
	cancel.SetDestination(inv.Destination())
	cancel.Laddr = inv.Laddr
	cancel.AppendHeader(sip.HeaderClone(via))
	cancel.AppendHeader(sip.HeaderClone(inv.From()))
	cancel.AppendHeader(sip.HeaderClone(inv.To()))
	cancel.AppendHeader(sip.HeaderClone(inv.CallID()))
	cancel.AppendHeader(&sip.CSeqHeader{SeqNo: inv.CSeq().SeqNo, MethodName: sip.CANCEL})
	maxFwd := sip.MaxForwardsHeader(70)
	cancel.AppendHeader(&maxFwd)
	cancel.SetBody(nil) // adds Content-Length: 0
	c.update(func(st *CallState) { st.Canceled = true })
	prebuilt := func(*sipgo.Client, *sip.Request) error { return nil }
	tx, err := c.t.client(c.transport).TransactionRequest(ctx, cancel, prebuilt)
	if err != nil {
		return err
	}
	defer tx.Terminate()
	for {
		select {
		case res := <-tx.Responses():
			if res.IsProvisional() {
				continue
			}
			if res.StatusCode != 200 {
				return fmt.Errorf("simtrunk: CANCEL got %d", res.StatusCode)
			}
			return nil
		case <-tx.Done():
			return fmt.Errorf("simtrunk: CANCEL: %w", tx.Err())
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
