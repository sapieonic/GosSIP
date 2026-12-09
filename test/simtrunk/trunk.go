package simtrunk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// OptionsNoAnswer makes the trunk drop OPTIONS requests silently.
const OptionsNoAnswer = -1

// Options configures a Trunk.
type Options struct {
	// IP is the address to bind (default 127.0.0.1). Use 127.0.0.2,
	// 127.0.0.3, ... to run several trunks with distinct source IPs.
	IP string
	// UDPPort and TCPPort are the ports to bind (0: ephemeral).
	UDPPort, TCPPort int
	// DisableUDP and DisableTCP skip a transport.
	DisableUDP, DisableTCP bool

	// Scripts maps a called number (the To user, else the Request-URI
	// user) to a script. More can be added with SetScript.
	Scripts map[string]Script
	// DefaultScript is used for numbers without a script. When nil, calls
	// are answered at once (Answer(0)).
	DefaultScript *Script

	// OptionsCode is the status for OPTIONS (0: 200; OptionsNoAnswer: drop).
	OptionsCode int

	// AllowedSources, when not empty, makes the trunk drop every request
	// whose source address is outside these prefixes, without a response
	// (like a carrier SBC with IP authentication). Dropped requests are
	// still recorded, with Dropped set.
	AllowedSources []netip.Prefix

	// Registrar makes the trunk accept REGISTER (nil: 405).
	Registrar *Registrar

	// SendToSource sends in-dialog requests over UDP to the peer's source
	// address instead of its Contact (TCP always uses the connection).
	SendToSource bool

	// UserAgent is the User-Agent and Server header value (default
	// "simtrunk").
	UserAgent string

	// Logger receives the trunk's and sipgo's logs (default: discarded).
	Logger *slog.Logger

	// Now is the clock for registration expiry (default time.Now).
	Now func() time.Time

	// WrapSIP, when set, wraps the UDP SIP socket (for example with test/netem to impair
	// every SIP message the trunk sends and receives over UDP). The returned connection
	// is what the trunk reads from and writes to; closing it must close pc.
	WrapSIP func(pc net.PacketConn) net.PacketConn
	// WrapRTP, when set, wraps each call's RTP socket in the same way; callID is the SIP
	// Call-ID of the call. The trunk keeps its address and SDP, so the peer sees the
	// same single RTP source.
	WrapRTP func(callID string, pc net.PacketConn) net.PacketConn
}

// Trunk is a simulated SIP trunk bound to one IP address. It answers calls
// by script, places calls (Dial), can act as a registrar, and records every
// SIP message and RTP statistic. All methods are safe for concurrent use.
type Trunk struct {
	opts Options
	ip   netip.Addr
	log  *slog.Logger
	now  func() time.Time

	ua     *sipgo.UserAgent
	srv    *sipgo.Server
	udpCli *sipgo.Client
	tcpCli *sipgo.Client
	auth   *digestAuth

	udpAddr netip.AddrPort
	tcpAddr netip.AddrPort
	udpConn net.PacketConn
	tcpLis  *tcpListener

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu          sync.Mutex
	changed     chan struct{}
	scripts     map[string]Script
	defScript   Script
	optionsCode int
	dropFilter  MessageMatch
	messages    []Message
	byCallID    map[string][]int // indexes into messages
	calls       map[string]*Call
	callOrder   []*Call
	tcpConns    map[string]*recordingConn // by remote addr
	registrar   *registrarState
	closed      bool
}

// New binds the listeners and starts serving.
func New(opts Options) (*Trunk, error) {
	if opts.IP == "" {
		opts.IP = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(opts.IP)
	if err != nil {
		return nil, fmt.Errorf("simtrunk: IP: %w", err)
	}
	if opts.DisableUDP && opts.DisableTCP {
		return nil, errors.New("simtrunk: both transports disabled")
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "simtrunk"
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	t := &Trunk{
		opts:        opts,
		ip:          ip,
		log:         log.With("component", "simtrunk", "ip", ip.String()),
		now:         now,
		auth:        newDigestAuth(),
		changed:     make(chan struct{}),
		scripts:     make(map[string]Script),
		defScript:   Answer(0),
		optionsCode: opts.OptionsCode,
		byCallID:    make(map[string][]int),
		calls:       make(map[string]*Call),
		tcpConns:    make(map[string]*recordingConn),
	}
	for k, v := range opts.Scripts {
		t.scripts[k] = v
	}
	if opts.DefaultScript != nil {
		t.defScript = *opts.DefaultScript
	}
	if opts.Registrar != nil {
		t.registrar = newRegistrarState(*opts.Registrar)
	}
	t.ctx, t.cancel = context.WithCancel(context.Background())

	if err := t.setup(); err != nil {
		t.cancel()
		return nil, err
	}
	return t, nil
}

func (t *Trunk) setup() error {
	sipLog := t.log.With("component", "sipgo")
	ua, err := sipgo.NewUA(
		sipgo.WithUserAgent(t.opts.UserAgent),
		sipgo.WithUserAgentHostname(t.ip.String()),
		sipgo.WithUserAgentTransportLayerOptions(
			sip.WithTransportLayerReadFilter(t.filter),
			sip.WithTransportLayerLogger(sipLog),
		),
		sipgo.WithUserAgentTransactionLayerOptions(
			sip.WithTransactionLayerLogger(sipLog),
			sip.WithTransactionLayerUnhandledResponseHandler(func(*sip.Response) {}),
		),
	)
	if err != nil {
		return fmt.Errorf("simtrunk: ua: %w", err)
	}
	t.ua = ua
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(sipLog))
	if err != nil {
		return fmt.Errorf("simtrunk: server: %w", err)
	}
	t.srv = srv
	srv.OnInvite(t.onInvite)
	srv.OnAck(t.onAck)
	srv.OnBye(t.onBye)
	srv.OnCancel(t.onCancel)
	srv.OnPrack(t.onPrack)
	srv.OnUpdate(t.onUpdate)
	srv.OnInfo(t.onInDialogSimple)
	srv.OnOptions(t.onOptions)
	srv.OnRegister(t.onRegister)
	srv.OnNoRoute(func(req *sip.Request, tx sip.ServerTransaction) {
		t.respond(tx, req, 405, "", nil)
	})

	if !t.opts.DisableUDP {
		pc, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(t.ip, uint16(t.opts.UDPPort))))
		if err != nil {
			t.closeUA()
			return fmt.Errorf("simtrunk: listen udp: %w", err)
		}
		t.udpAddr = pc.LocalAddr().(*net.UDPAddr).AddrPort()
		var sipConn net.PacketConn = pc
		if t.opts.WrapSIP != nil {
			sipConn = t.opts.WrapSIP(pc)
		}
		t.udpConn = &recordingPacketConn{PacketConn: sipConn, t: t}
		t.wg.Go(func() { _ = srv.ServeUDP(t.udpConn) })
		cli, err := sipgo.NewClient(ua,
			sipgo.WithClientLogger(sipLog),
			sipgo.WithClientHostname(t.ip.String()),
			sipgo.WithClientPort(int(t.udpAddr.Port())),
			sipgo.WithClientConnectionAddr(t.udpAddr.String()))
		if err != nil {
			t.closeUA()
			return fmt.Errorf("simtrunk: udp client: %w", err)
		}
		t.udpCli = cli
		// Wait until sipgo has pooled the listener, so the first request we
		// send leaves from it.
		for range 1000 {
			if _, err := ua.TransportLayer().GetConnection("udp", t.udpAddr.String()); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	if !t.opts.DisableTCP {
		l, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(t.ip, uint16(t.opts.TCPPort))))
		if err != nil {
			t.closeUA()
			return fmt.Errorf("simtrunk: listen tcp: %w", err)
		}
		t.tcpAddr = l.Addr().(*net.TCPAddr).AddrPort()
		t.tcpLis = newTCPListener(l, t)
		t.wg.Go(func() { _ = srv.ServeTCP(t.tcpLis) })
		cli, err := sipgo.NewClient(ua,
			sipgo.WithClientLogger(sipLog),
			sipgo.WithClientHostname(t.ip.String()),
			sipgo.WithClientPort(int(t.tcpAddr.Port())))
		if err != nil {
			t.closeUA()
			return fmt.Errorf("simtrunk: tcp client: %w", err)
		}
		t.tcpCli = cli
	}
	return nil
}

func (t *Trunk) closeUA() {
	if t.udpConn != nil {
		_ = t.udpConn.Close()
	}
	if t.tcpLis != nil {
		_ = t.tcpLis.Close()
	}
	_ = t.ua.Close()
}

// Close ends every call's media, closes the listeners and waits for the
// serving goroutines.
func (t *Trunk) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	calls := slices.Clone(t.callOrder)
	conns := make([]*recordingConn, 0, len(t.tcpConns))
	for _, c := range t.tcpConns {
		conns = append(conns, c)
	}
	t.mu.Unlock()
	t.cancel()
	for _, c := range calls {
		c.finish()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	t.closeUA()
	t.wg.Wait()
	t.notify()
	return nil
}

// IP returns the bound IP address.
func (t *Trunk) IP() netip.Addr { return t.ip }

// UDPAddr returns the bound UDP address (invalid if UDP is disabled).
func (t *Trunk) UDPAddr() netip.AddrPort { return t.udpAddr }

// TCPAddr returns the bound TCP address (invalid if TCP is disabled).
func (t *Trunk) TCPAddr() netip.AddrPort { return t.tcpAddr }

// Addr returns the bound "ip:port" for "UDP" or "TCP" (case insensitive).
func (t *Trunk) Addr(transport string) string {
	if strings.EqualFold(transport, "tcp") {
		return t.tcpAddr.String()
	}
	return t.udpAddr.String()
}

// SetScript sets the script for a called number.
func (t *Trunk) SetScript(number string, s Script) {
	t.mu.Lock()
	t.scripts[number] = s
	t.mu.Unlock()
}

// SetDefaultScript sets the script for numbers without one.
func (t *Trunk) SetDefaultScript(s Script) {
	t.mu.Lock()
	t.defScript = s
	t.mu.Unlock()
}

// SetOptionsCode changes the OPTIONS behaviour (0: 200; OptionsNoAnswer:
// drop; otherwise that status).
func (t *Trunk) SetOptionsCode(code int) {
	t.mu.Lock()
	t.optionsCode = code
	t.mu.Unlock()
}

// SetDropFilter drops every received message that matches, after recording
// it (nil removes the filter). Use it to simulate loss.
func (t *Trunk) SetDropFilter(m MessageMatch) {
	t.mu.Lock()
	t.dropFilter = m
	t.mu.Unlock()
}

func (t *Trunk) scriptFor(req *sip.Request) Script {
	t.mu.Lock()
	defer t.mu.Unlock()
	if to := req.To(); to != nil {
		if s, ok := t.scripts[to.Address.User]; ok {
			return s
		}
	}
	if s, ok := t.scripts[req.Recipient.User]; ok {
		return s
	}
	return t.defScript
}

// Messages returns every SIP message recorded so far, in order.
func (t *Trunk) Messages() []Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.messages)
}

// Calls returns every call, in order of creation.
func (t *Trunk) Calls() []*Call {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.callOrder)
}

// Call returns the call with this Call-ID, or nil.
func (t *Trunk) Call(callID string) *Call {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[callID]
}

// Wait blocks until cond returns true or ctx ends. cond is evaluated now
// and after every recorded change (message, call state, RTP packet); it
// must not block.
func (t *Trunk) Wait(ctx context.Context, cond func() bool) error {
	for {
		t.mu.Lock()
		ch := t.changed
		t.mu.Unlock()
		if cond() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("simtrunk: wait: %w", context.Cause(ctx))
		case <-ch:
		}
	}
}

// WaitCall waits for a call that matches (nil matches any call).
func (t *Trunk) WaitCall(ctx context.Context, match func(*Call) bool) (*Call, error) {
	var found *Call
	err := t.Wait(ctx, func() bool {
		for _, c := range t.Calls() {
			if match == nil || match(c) {
				found = c
				return true
			}
		}
		return false
	})
	return found, err
}

// WaitMessage waits for a recorded message that matches, among all
// messages (including ones recorded before the call).
func (t *Trunk) WaitMessage(ctx context.Context, match MessageMatch) (Message, error) {
	var found Message
	err := t.Wait(ctx, func() bool {
		for _, m := range t.Messages() {
			if match(m) {
				found = m
				return true
			}
		}
		return false
	})
	return found, err
}

func (t *Trunk) notify() {
	t.mu.Lock()
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
}

// recordRaw parses and stores one message.
func (t *Trunk) recordRaw(dir Direction, transport, local, remote string, raw []byte, dropped bool) Message {
	m := Message{
		Time:      time.Now(),
		Dir:       dir,
		Transport: transport,
		Local:     local,
		Remote:    remote,
		Raw:       slices.Clone(raw),
		Dropped:   dropped,
	}
	if msg, err := sip.ParseMessage(slices.Clone(raw)); err == nil {
		m.Msg = msg
	}
	t.mu.Lock()
	m.Seq = len(t.messages) + 1
	t.messages = append(t.messages, m)
	if id := m.CallID(); id != "" {
		t.byCallID[id] = append(t.byCallID[id], len(t.messages)-1)
	}
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
	t.log.Debug("sip", "dir", dir.String(), "transport", transport, "remote", remote, "msg", m.String())
	return m
}

// recordSendError marks a recorded outgoing message as not sent.
func (t *Trunk) recordSendError(seq int, err error) {
	t.mu.Lock()
	if seq > 0 && seq <= len(t.messages) {
		t.messages[seq-1].SendErr = err.Error()
	}
	t.mu.Unlock()
	t.notify()
}

func (t *Trunk) callMessages(callID string) []Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	idx := t.byCallID[callID]
	out := make([]Message, 0, len(idx))
	for _, i := range idx {
		out = append(out, t.messages[i])
	}
	return out
}

func (t *Trunk) client(transport string) *sipgo.Client {
	if strings.EqualFold(transport, "TCP") {
		return t.tcpCli
	}
	return t.udpCli
}

func (t *Trunk) contact(transport string) sip.ContactHeader {
	port := int(t.udpAddr.Port())
	var params sip.HeaderParams
	if strings.EqualFold(transport, "TCP") {
		port = int(t.tcpAddr.Port())
		params = sip.NewParams()
		params.Add("transport", "tcp")
	}
	return sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "simtrunk", Host: t.ip.String(), Port: port, UriParams: params}}
}

// respond sends a response built from the request.
func (t *Trunk) respond(tx sip.ServerTransaction, req *sip.Request, code int, reason string, body []byte, hdrs ...sip.Header) {
	res := sip.NewResponseFromRequest(req, code, reasonPhrase(code, reason), body)
	res.AppendHeader(sip.NewHeader("Server", t.opts.UserAgent))
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	if body != nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	if err := tx.Respond(res); err != nil {
		t.log.Debug("respond failed", "code", code, "err", err)
	}
}

func (t *Trunk) onOptions(req *sip.Request, tx sip.ServerTransaction) {
	if c := t.inDialogCall(req); c != nil {
		t.respond(tx, req, 200, "", nil)
		return
	}
	t.mu.Lock()
	code := t.optionsCode
	t.mu.Unlock()
	if code == 0 {
		code = 200
	}
	if code < 0 {
		return // dropped in the filter; a retransmission may race here
	}
	t.respond(tx, req, code, "", nil, sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, OPTIONS, UPDATE, PRACK, INFO"))
}
