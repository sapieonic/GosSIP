package dialog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/sip"
)

// Layer is the dialog layer of one sip.Stack: it creates outbound calls
// and routes every in-dialog request and unmatched response of the stack to
// its dialog by Call-ID and tags (unknown dialog: 481). Create one per
// Stack with New. It is safe for concurrent use.
type Layer struct {
	net network
	cfg Config
	log *slog.Logger

	mu      sync.RWMutex
	table   map[dialogKey]*dialog
	callIDs map[string]int         // live entries of table per Call-ID (HasCallID)
	tcpUse  map[netip.AddrPort]int // TCP entries of table per peer (ConnInUse)
	closed  bool
	inbound atomic.Pointer[InboundHandler]
}

// handledMethods are the methods the layer takes over on the stack.
var handledMethods = []siplib.RequestMethod{
	siplib.INVITE, siplib.ACK, siplib.BYE, siplib.CANCEL,
	siplib.UPDATE, siplib.INFO, siplib.PRACK,
}

// New attaches a dialog layer to stack: it registers handlers for INVITE,
// ACK, BYE, CANCEL, UPDATE, INFO and PRACK and takes over the stack's
// unhandled-response hook. New INVITEs (no To tag) go to the handler set
// with SetInbound, and get 480 without one.
func New(stack *sip.Stack, cfg Config) (*Layer, error) {
	if stack == nil {
		return nil, errors.New("dialog: nil stack")
	}
	return newLayer(stackNetwork{s: stack}, cfg)
}

func newLayer(n network, cfg Config) (*Layer, error) {
	cfg.withDefaults()
	l := &Layer{
		net:     n,
		cfg:     cfg,
		log:     cfg.Logger.With("component", "sip_dialog"),
		table:   make(map[dialogKey]*dialog),
		callIDs: make(map[string]int),
		tcpUse:  make(map[netip.AddrPort]int),
	}
	for _, m := range handledMethods {
		if err := n.handle(m, l.serve); err != nil {
			return nil, err
		}
	}
	n.onUnhandledResponse(l.onUnhandledResponse)
	return l, nil
}

// Close ends every dialog at once, without sending anything (end calls with
// Bye or Cancel first; drain does), detaches the handlers and refuses new
// Invites.
func (l *Layer) Close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	ds := make([]*dialog, 0, len(l.table))
	for _, d := range l.table {
		ds = append(ds, d)
	}
	l.mu.Unlock()
	for _, d := range ds {
		d.post(closeMsg{})
	}
	for _, d := range ds {
		<-d.done
	}
	for _, m := range handledMethods {
		_ = l.net.handle(m, nil)
	}
	l.net.onUnhandledResponse(nil)
}

// Len returns the number of entries in the routing table, lingering ones
// included.
func (l *Layer) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.table)
}

// HasCallID reports whether a dialog with this Call-ID is in the routing
// table: an outbound call from Invite on, an inbound one from the moment
// its INVITE passed the layer's checks (before Accept), answered or not,
// until it leaves the table after its linger time. It only takes a read
// lock and a map lookup, so the SIP stack's read filter may call it for
// every packet (sip.Config.KnownDialog).
func (l *Layer) HasCallID(callID string) bool {
	if callID == "" {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.callIDs[callID] > 0
}

// Known reports whether the routing table holds a dialog with this Call-ID
// whose local tag is localTag (the To tag of a request the peer sends in
// it); with an empty localTag, whether it holds any dialog with this Call-ID
// (HasCallID). Like HasCallID it only takes a read lock and a map lookup, so
// the SIP stack's read filter may call it for every packet
// (sip.Config.KnownDialog).
func (l *Layer) Known(callID, localTag string) bool {
	if localTag == "" {
		return l.HasCallID(callID)
	}
	if callID == "" {
		return false
	}
	return l.lookup(callID, localTag) != nil
}

// ConnInUse reports whether a dialog in the routing table, lingering ones
// included, runs over TCP with remote as its peer address (the trunk
// address an outbound INVITE went to, or the source of an inbound one). It
// only takes a read lock and a map lookup (sip.Config.ConnInUse), so the
// stack keeps that connection open past its idle timeout for as long as
// the call lasts.
func (l *Layer) ConnInUse(remote netip.AddrPort) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.tcpUse[remote] > 0
}

func (l *Layer) register(d *dialog) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if _, dup := l.table[d.key]; dup {
		return fmt.Errorf("%w: duplicate Call-ID", ErrInvalidTarget)
	}
	if u := d.uas; u != nil && l.callIDs[d.key.callID] > 0 {
		// RFC 3261 §8.2.2.2: a new INVITE with the Call-ID, From tag and
		// CSeq of one we already have, arriving outside its transaction
		// (forked to us twice, or retransmitted after it ended), is merged.
		for k, o := range l.table {
			if k.callID == d.key.callID && o.uas != nil && o.uas.remoteTag == u.remoteTag && o.uas.seq == u.seq {
				return errMerged
			}
		}
	}
	l.table[d.key] = d
	l.callIDs[d.key.callID]++
	if d.transport == sip.TCP {
		l.tcpUse[d.dest]++
	}
	return nil
}

func (l *Layer) unregister(d *dialog) {
	l.mu.Lock()
	if l.table[d.key] == d {
		delete(l.table, d.key)
		if n := l.callIDs[d.key.callID] - 1; n > 0 {
			l.callIDs[d.key.callID] = n
		} else {
			delete(l.callIDs, d.key.callID)
		}
		if d.transport == sip.TCP {
			if n := l.tcpUse[d.dest] - 1; n > 0 {
				l.tcpUse[d.dest] = n
			} else {
				delete(l.tcpUse, d.dest)
			}
		}
	}
	l.mu.Unlock()
}

// KnownBytes is Known on the bytes of a datagram, for the SIP stack's read filter
// (sip.Config.KnownDialog): the map lookups convert the bytes without allocating, so the
// per-packet check costs no garbage. It does not retain its arguments.
func (l *Layer) KnownBytes(callID, localTag []byte) bool {
	if len(callID) == 0 {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if len(localTag) == 0 {
		return l.callIDs[string(callID)] > 0
	}
	return l.table[dialogKey{callID: string(callID), localTag: string(localTag)}] != nil
}

func (l *Layer) lookup(callID, localTag string) *dialog {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.table[dialogKey{callID: callID, localTag: localTag}]
}

// Invite sends an INVITE to t and returns the dialog once the request has
// been handed to the transport. ctx bounds only that step (a TCP connect):
// the call's lifetime is driven by Cancel, Abandon and Bye. An error means
// nothing was sent (not_sent); no events follow.
func (l *Layer) Invite(ctx context.Context, t Target, p InviteParams) (*OutboundDialog, error) {
	d, err := l.newOutbound(t, p)
	if err != nil {
		return nil, err
	}
	u := d.uac
	req := d.buildInvite(u.seq, d.payload, nil)
	u.invite = req.Clone()
	snap := u.invite.Clone()
	if err := l.register(d); err != nil {
		d.send.close()
		d.events.abandon()
		return nil, err
	}
	go d.run() //nolint:contextcheck // a dialog outlives the caller's context by design
	tx, err := l.net.request(ctx, d.transport, req)
	if err != nil {
		d.post(closeMsg{})
		<-d.done
		return nil, fmt.Errorf("dialog: send INVITE: %w", err)
	}
	d.adoptTx(kindInvite, snap, tx)
	d.post(callMsg{f: d.startTCPCheck})
	return &OutboundDialog{d: d}, nil
}

func (l *Layer) newOutbound(t Target, p InviteParams) (*dialog, error) {
	if len(t.Addrs) == 0 || !t.Addrs[0].IsValid() {
		return nil, fmt.Errorf("%w: no pinned address", ErrInvalidTarget)
	}
	if t.Transport != sip.UDP && t.Transport != sip.TCP {
		return nil, fmt.Errorf("%w: transport %q", ErrInvalidTarget, t.Transport)
	}
	if p.Media == nil {
		return nil, fmt.Errorf("%w: no SDP session", ErrInvalidTarget)
	}
	if p.To == "" || p.From == "" {
		return nil, fmt.Errorf("%w: missing number", ErrInvalidTarget)
	}
	port := t.Port
	if port <= 0 || port > 65535 {
		port = 5060
	}
	host := t.Host
	if host == "" {
		host = t.Addrs[0].Unmap().String()
	}
	fromHost := t.FromHost
	if fromHost == "" {
		fromHost = l.net.advertised(t.Transport).Addr().String()
	}
	callID := p.CallID
	if callID == "" {
		callID = randomHex(16)
	}
	// A number the format would turn into another one (a national +91 0… becomes the
	// international "00…") is never written; session.Manager.Dial refuses it first.
	callee, okTo := sip.DialString(p.To, t.NumberFormat, t.CountryCode)
	caller, okFrom := sip.DialString(p.From, t.NumberFormat, t.CountryCode)
	if !okTo || !okFrom {
		return nil, fmt.Errorf("%w: number changes meaning in format %q", ErrInvalidTarget, t.NumberFormat)
	}
	ruri := siplib.Uri{Scheme: "sip", User: callee, Host: host}
	if port != 5060 {
		ruri.Port = port
	}
	d := &dialog{
		l:          l,
		key:        dialogKey{callID: callID, localTag: core.NewSIPTag()},
		transport:  t.Transport,
		target:     t,
		dest:       netip.AddrPortFrom(t.Addrs[0].Unmap(), uint16(port)),
		requestURI: ruri,
		fromURI:    siplib.Uri{Scheme: "sip", User: caller, Host: fromHost},
		toURI:      siplib.Uri{Scheme: "sip", User: callee, Host: host},
		contact:    l.net.contact(t.Transport, l.cfg.ContactUser),
		inbox:      make(chan any, 256),
		done:       make(chan struct{}),
		events:     newEventQueue(),
		localCSeq:  randomCSeq(),
		media:      p.Media,
		codecs:     append([]sdp.Codec(nil), p.Codecs...),
		acks:       make(map[ackKey]*siplib.Request),
	}
	d.send = newSender(d.panicked)
	d.log = l.log.With("call_id", callID)
	d.payload = invitePayload{offer: d.media.Offer(d.codecs)}
	d.uac = &uacState{
		seq:            d.localCSeq,
		sessionExpires: l.cfg.SessionExpires,
		minSE:          l.cfg.MinSE,
		early:          make(map[string]*leg),
		earlyBye:       make(map[string]int),
		onChallenge:    p.OnChallenge,
	}
	return d, nil
}

// --- routing ---

// serve is the stack handler for every method the layer takes over.
func (l *Layer) serve(req *siplib.Request, tx siplib.ServerTransaction) {
	if req.CallID() == nil || req.From() == nil || req.To() == nil || req.CSeq() == nil {
		if !req.IsAck() {
			respond(l.log, tx, siplib.NewResponseFromRequest(req, 400, "Missing Mandatory Header", nil))
		}
		return
	}
	localTag := toTag(req)
	if localTag == "" {
		switch req.Method {
		case siplib.INVITE:
			l.newInvite(req, tx)
		case siplib.ACK:
		default:
			respond(l.log, tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		}
		return
	}
	d := l.lookup(callIDOf(req), localTag)
	if d == nil || req.Method == siplib.CANCEL {
		// A CANCEL matching a pending transaction never reaches a handler:
		// sipgo answers it. One that does matches nothing.
		if !req.IsAck() {
			l.cfg.Count(CountUnknownDialog)
			respond(l.log, tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		}
		return
	}
	if req.IsAck() {
		d.post(inAck{req: req})
		return
	}
	reply := make(chan *siplib.Response, 1)
	if !d.post(inRequest{req: req, tx: tx, reply: reply}) {
		respond(l.log, tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	select {
	case res := <-reply:
		if res != nil {
			respond(l.log, tx, res)
		}
	case <-d.done:
		select {
		case res := <-reply:
			if res != nil {
				respond(l.log, tx, res)
			}
		default:
			respond(l.log, tx, siplib.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		}
	}
}

// onUnhandledResponse routes responses that match no client transaction
// (2xx retransmissions after the INVITE transaction ended, anything after
// Abandon) to their dialog by Call-ID and From tag.
func (l *Layer) onUnhandledResponse(res *siplib.Response) {
	cs := res.CSeq()
	if cs == nil || cs.MethodName != siplib.INVITE {
		// Only INVITE responses need the dialog once their transaction is
		// gone; stray non-INVITE responses are retransmissions.
		l.log.Debug("unmatched SIP response", "status", res.StatusCode, "call_id", callIDOf(res))
		return
	}
	d := l.lookup(callIDOf(res), fromTag(res))
	if d == nil {
		l.log.Debug("unmatched SIP response", "status", res.StatusCode, "call_id", callIDOf(res))
		return
	}
	d.post(txResponse{kind: kindInvite, res: res})
}

func respond(log *slog.Logger, tx siplib.ServerTransaction, res *siplib.Response) {
	if err := tx.Respond(res); err != nil {
		log.Debug("SIP respond failed", "status", res.StatusCode, "error", err)
	}
}
