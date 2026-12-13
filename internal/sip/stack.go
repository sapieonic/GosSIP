// Package sip wires sipgo for the edge: one UserAgent with a Server and one
// Client per transport, UDP and TCP listeners bound to BindIP with ExternalIP
// in Via and Contact, a source filter in front of the parser, default answers
// for requests nobody handles, and small header helpers (Reason, number
// formats, caller ID, session timers, option tags, Retry-After, RSeq/RAck,
// digest realm). The dialog layer (internal/sip/dialog) builds on the
// clients, the handler registry and OnUnhandledResponse.
package sip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
)

// MaxUDPMessage is the largest SIP message the stack sends over UDP. sipgo
// refuses to send a UDP message within 200 bytes of its package-level
// UDPMTUSize (1500 by default), which would make every 200 OK to a large
// inbound INVITE, or any INVITE with a large SDP, fail to go out. GosSIP
// pins each trunk to one transport and never switches to TCP for a large
// request (RFC 3261 §18.1.1), so it lets the IP layer fragment instead and
// raises sipgo's limit, a process-wide setting, once when this package is
// initialised (before any transport can read it).
const MaxUDPMessage = 65000 - 200

func init() { siplib.UDPMTUSize = MaxUDPMessage + 200 }

// MaxUDPReceive is the UDP receive limit: a datagram of this size or more is
// dropped before parsing and reported as ReasonTooLarge. sipgo reads every
// UDP datagram into a buffer of siplib.TransportBufferReadSize (32 KiB), so
// the kernel silently cuts a longer one to exactly that size; the edge does
// not raise the buffer because sipgo uses the same size for every TCP
// connection's read buffer (ADR 0042). The edge itself sends UDP messages up
// to MaxUDPMessage; a trunk must read those, the edge never needs to read
// its own.
var MaxUDPReceive = int(siplib.TransportBufferReadSize)

// Stack is the edge's SIP endpoint. Create it with New, attach handlers with
// Handle, then Start it. It is safe for concurrent use.
type Stack struct {
	cfg Config
	log *slog.Logger

	ua     *sipgo.UserAgent
	srv    *sipgo.Server
	udpCli *sipgo.Client
	tcpCli *sipgo.Client

	udpConn *net.UDPConn
	tcpLn   *filterListener
	streams tcpStreams     // framing state of TCP connections (readFilter)
	conns   connLimiter    // accepted TCP connections per source IP
	peers   tcpPeers       // remotes of TCP connections, for cfg.ConnInUse
	udpAddr netip.AddrPort // bound
	tcpAddr netip.AddrPort // bound

	known     func(callID, toTag []byte) bool // cfg.KnownDialog on bytes; nil without it
	handlers  [8]atomic.Pointer[Handler]      // indexed like Methods
	unhandled atomic.Pointer[func(*siplib.Response)]

	startOnce sync.Once
	closeOnce sync.Once
	closing   chan struct{}
	done      chan struct{}
	wg        sync.WaitGroup
	errMu     sync.Mutex
	err       error
}

// New opens the UDP and TCP listening sockets on cfg.BindIP and builds the
// sipgo UserAgent, Server and clients. Nothing is read until Start.
func New(cfg Config) (*Stack, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg.withDefaults()
	s := &Stack{
		cfg:     cfg,
		log:     slog.New(NewLogHandler(cfg.Logger.Handler())).With("component", "sip"),
		conns:   connLimiter{maxPerIP: cfg.MaxTCPConnsPerIP, max: cfg.MaxTCPConns},
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	if kd := cfg.KnownDialog; kd != nil {
		s.known = func(id, tag []byte) bool { return kd(string(id), string(tag)) }
		s.streams.known = s.known
	}
	if err := s.listen(); err != nil {
		return nil, err
	}
	if err := s.build(); err != nil {
		s.closeSockets()
		return nil, err
	}
	return s, nil
}

func (s *Stack) listen() error {
	uc, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(s.cfg.BindIP, uint16(s.cfg.UDPPort))))
	if err != nil {
		return fmt.Errorf("sip: listen udp: %w", err)
	}
	lc := net.ListenConfig{}
	tl, err := lc.Listen(context.Background(), "tcp4", netip.AddrPortFrom(s.cfg.BindIP, uint16(s.cfg.TCPPort)).String())
	if err != nil {
		_ = uc.Close()
		return fmt.Errorf("sip: listen tcp: %w", err)
	}
	s.udpConn = uc
	s.tcpLn = &filterListener{Listener: tl, s: s}
	s.udpAddr = uc.LocalAddr().(*net.UDPAddr).AddrPort()
	s.tcpAddr = tl.Addr().(*net.TCPAddr).AddrPort()
	return nil
}

func (s *Stack) build() error {
	logger := s.log
	bind := s.cfg.BindIP
	tcp := &siplib.TransportTCP{
		ReadTimeout:  s.cfg.TCPIdleTimeout,
		WriteTimeout: s.cfg.TCPWriteTimeout,
		DialerCreate: func(laddr net.Addr) net.Dialer {
			d := net.Dialer{Timeout: s.cfg.TCPDialTimeout, LocalAddr: &net.TCPAddr{IP: bind.AsSlice()}}
			if a, ok := laddr.(*net.TCPAddr); ok && a != nil && a.IP != nil {
				d.LocalAddr = a
			}
			return d
		},
	}
	ext := s.cfg.ExternalIP.String()
	ua, err := sipgo.NewUA(
		sipgo.WithUserAgent(s.cfg.UserAgent),
		sipgo.WithUserAgentHostname(ext),
		sipgo.WithUserAgentTransportLayerOptions(
			siplib.WithTransportLayerLogger(logger),
			siplib.WithTransportLayerReadFilter(s.readFilter),
			siplib.WithTransportLayerTransports(siplib.TransportsConfig{TCP: tcp}),
		),
		sipgo.WithUserAgentTransactionLayerOptions(
			siplib.WithTransactionLayerLogger(logger),
			siplib.WithTransactionLayerUnhandledResponseHandler(s.unhandledResponse),
		),
	)
	if err != nil {
		return fmt.Errorf("sip: user agent: %w", err)
	}
	srv, err := sipgo.NewServer(ua, sipgo.WithServerLogger(logger))
	if err != nil {
		_ = ua.Close()
		return fmt.Errorf("sip: server: %w", err)
	}
	// UDP: send from the listening socket (symmetric signalling). The
	// connection address must be exactly the listener's LocalAddr string,
	// or sipgo opens an ephemeral socket instead (LE §2.2).
	udpCli, err := sipgo.NewClient(ua,
		sipgo.WithClientLogger(logger),
		sipgo.WithClientHostname(ext),
		sipgo.WithClientPort(int(s.udpAddr.Port())),
		sipgo.WithClientConnectionAddr(s.udpConn.LocalAddr().String()),
	)
	if err != nil {
		_ = ua.Close()
		return fmt.Errorf("sip: udp client: %w", err)
	}
	// TCP: ephemeral source port (normal), Via still advertises our port.
	tcpCli, err := sipgo.NewClient(ua,
		sipgo.WithClientLogger(logger),
		sipgo.WithClientHostname(ext),
		sipgo.WithClientPort(int(s.tcpAddr.Port())),
	)
	if err != nil {
		_ = ua.Close()
		return fmt.Errorf("sip: tcp client: %w", err)
	}
	s.ua, s.srv, s.udpCli, s.tcpCli = ua, srv, udpCli, tcpCli
	s.registerHandlers()
	return nil
}

// Start serves both listeners until ctx is cancelled or Close is called. It
// returns once the UDP listener is registered with sipgo, so requests sent
// through Client(UDP) leave from the listening socket. Calling it twice is an
// error.
func (s *Stack) Start(ctx context.Context) error {
	started := false
	s.startOnce.Do(func() { started = true })
	if !started {
		return errors.New("sip: stack already started")
	}
	select {
	case <-s.closing:
		close(s.done) // a concurrent Close waits for it
		return errors.New("sip: stack closed")
	default:
	}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.setErr(s.srv.ServeUDP(s.udpConn))
	}()
	go func() {
		defer s.wg.Done()
		s.setErr(s.srv.ServeTCP(s.tcpLn))
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-s.closing:
		}
	}()
	if s.cfg.ConnInUse != nil {
		go s.keepConnsInUse()
	}
	go func() {
		s.wg.Wait()
		close(s.done)
	}()
	return s.waitUDPReady(ctx)
}

func (s *Stack) waitUDPReady(ctx context.Context) error {
	pool := s.ua.TransportLayer().Pool("udp")
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for pool.Size() == 0 {
		select {
		case <-tick.C:
		case <-deadline.C:
			return errors.New("sip: udp listener did not start")
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return fmt.Errorf("sip: listener stopped: %w", s.Err())
		}
	}
	return nil
}

func (s *Stack) setErr(err error) {
	if err == nil || errors.Is(err, net.ErrClosed) {
		return
	}
	select {
	case <-s.closing:
		return // errors caused by Close
	default:
	}
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
	s.log.Error("SIP listener stopped", "error", err)
}

// Close stops the listeners and the user agent (transactions and
// connections). It is idempotent.
func (s *Stack) Close() error {
	s.closeOnce.Do(func() {
		close(s.closing)
		s.closeSockets()
		_ = s.ua.Close()
	})
	started := true
	s.startOnce.Do(func() { started = false })
	if started {
		<-s.done
	} else {
		close(s.done)
	}
	return nil
}

func (s *Stack) closeSockets() {
	_ = s.udpConn.Close()
	_ = s.tcpLn.Close()
}

// Done is closed when both listeners have stopped.
func (s *Stack) Done() <-chan struct{} { return s.done }

// Err returns the first error that stopped a listener other than Close.
func (s *Stack) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

// UA returns the sipgo user agent (transport and transaction layers).
func (s *Stack) UA() *sipgo.UserAgent { return s.ua }

// Server returns the sipgo server. Register handlers through Handle, not
// on the server directly: Handle is safe while serving.
func (s *Stack) Server() *sipgo.Server { return s.srv }

// Client returns the client for t: requests through Client(UDP) leave from
// the UDP listening socket; Client(TCP) dials from BindIP or reuses an open
// connection to the destination. Both write ExternalIP and the listening
// port into Via. It returns nil for an unknown transport.
func (s *Stack) Client(t Transport) *sipgo.Client {
	switch t {
	case UDP:
		return s.udpCli
	case TCP:
		return s.tcpCli
	}
	return nil
}

// LocalAddr returns the bound listening address for t.
func (s *Stack) LocalAddr(t Transport) netip.AddrPort {
	if t == TCP {
		return s.tcpAddr
	}
	return s.udpAddr
}

// AdvertisedAddr returns ExternalIP with the listening port of t, as written
// into Via and Contact.
func (s *Stack) AdvertisedAddr(t Transport) netip.AddrPort {
	return netip.AddrPortFrom(s.cfg.ExternalIP, s.LocalAddr(t).Port())
}

// Contact returns a Contact header for t: <sip:user@ExternalIP:port>, with
// ;transport=tcp for TCP. Always pass an explicit Contact: sipgo only fills
// one in from Via when its port is 0 (LE §2.2).
func (s *Stack) Contact(t Transport, user string) *siplib.ContactHeader {
	a := s.AdvertisedAddr(t)
	u := siplib.Uri{Scheme: "sip", User: user, Host: a.Addr().String(), Port: int(a.Port())}
	if t == TCP {
		u.UriParams = siplib.NewParams()
		u.UriParams.Add("transport", "tcp")
	}
	return &siplib.ContactHeader{Address: u}
}

// NewRequest builds a request to recipient that is sent to dest (a pinned
// trunk address, never resolved again) over t. The transport is upper-case
// so Via says SIP/2.0/TCP (LE §2.2). sipgo adds Via, From, To, Call-ID,
// CSeq, Max-Forwards and Content-Length when the request is sent through
// Client(t), unless they are already present.
func NewRequest(method siplib.RequestMethod, recipient siplib.Uri, dest netip.AddrPort, t Transport) *siplib.Request {
	req := siplib.NewRequest(method, recipient)
	req.SetTransport(string(t))
	req.SetDestination(net.JoinHostPort(dest.Addr().Unmap().String(), strconv.Itoa(int(dest.Port()))))
	return req
}
