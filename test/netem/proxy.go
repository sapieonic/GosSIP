package netem

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// ProxyOptions configures a Proxy.
type ProxyOptions struct {
	// Listen is the address clients send to (port 0: ephemeral).
	Listen netip.AddrPort
	// Upstream is the server every client's packets are relayed to.
	Upstream netip.AddrPort
	// UpstreamBind is the local IP of the per-client upstream sockets (default: Listen's IP).
	UpstreamBind netip.Addr
	// ToUpstream and ToClient impair each direction (nil: clean).
	ToUpstream, ToClient *Link
	// UpstreamRewrite and ClientRewrite, when set, rewrite every packet before it is
	// impaired (towards the server and towards the client respectively). See ReplaceAll.
	UpstreamRewrite, ClientRewrite func([]byte) []byte
}

// Proxy is a UDP relay with impairment. Each client source address gets its own upstream
// socket, which stays that client's source towards the server for the proxy's lifetime,
// and the server's replies on that socket go back to the client from the listening
// socket. See the package documentation for using it with SIP.
type Proxy struct {
	opts ProxyOptions
	ln   *net.UDPConn

	mu       sync.Mutex
	sessions map[netip.AddrPort]*net.UDPConn
	closed   bool
	wg       sync.WaitGroup
}

// NewProxy binds the listening socket and starts relaying.
func NewProxy(o ProxyOptions) (*Proxy, error) {
	if !o.Upstream.IsValid() {
		return nil, errors.New("netem: proxy needs an upstream address")
	}
	if !o.UpstreamBind.IsValid() {
		o.UpstreamBind = o.Listen.Addr()
	}
	ln, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(o.Listen))
	if err != nil {
		return nil, err
	}
	p := &Proxy{opts: o, ln: ln, sessions: map[netip.AddrPort]*net.UDPConn{}}
	p.wg.Go(p.clientLoop)
	return p, nil
}

// Addr is the listening address clients send to.
func (p *Proxy) Addr() netip.AddrPort { return p.ln.LocalAddr().(*net.UDPAddr).AddrPort() }

// Sessions returns the number of clients seen.
func (p *Proxy) Sessions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sessions)
}

// UpstreamSource returns the upstream socket address used for client (the source the
// server sees), if the client has been seen.
func (p *Proxy) UpstreamSource(client netip.AddrPort) (netip.AddrPort, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	up, ok := p.sessions[client]
	if !ok {
		return netip.AddrPort{}, false
	}
	return up.LocalAddr().(*net.UDPAddr).AddrPort(), true
}

// Close stops relaying and waits for the relay goroutines.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	err := p.ln.Close()
	for _, up := range p.sessions {
		_ = up.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
	return err
}

func (p *Proxy) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *Proxy) session(client netip.AddrPort) (*net.UDPConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, net.ErrClosed
	}
	if up, ok := p.sessions[client]; ok {
		return up, nil
	}
	up, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(p.opts.UpstreamBind, 0)))
	if err != nil {
		return nil, err
	}
	p.sessions[client] = up
	p.wg.Go(func() { p.upstreamLoop(client, up) })
	return up, nil
}

func (p *Proxy) clientLoop() {
	buf := make([]byte, 65536)
	for {
		n, from, err := p.ln.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		up, err := p.session(from)
		if err != nil {
			continue
		}
		pkt := buf[:n]
		if p.opts.UpstreamRewrite != nil {
			pkt = p.opts.UpstreamRewrite(append([]byte(nil), pkt...))
		}
		dst := p.opts.Upstream
		for _, d := range p.opts.ToUpstream.Process(pkt, time.Now()) {
			p.send(up, d, dst)
		}
	}
}

func (p *Proxy) upstreamLoop(client netip.AddrPort, up *net.UDPConn) {
	buf := make([]byte, 65536)
	for {
		n, _, err := up.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		pkt := buf[:n]
		if p.opts.ClientRewrite != nil {
			pkt = p.opts.ClientRewrite(append([]byte(nil), pkt...))
		}
		for _, d := range p.opts.ToClient.Process(pkt, time.Now()) {
			p.send(p.ln, d, client)
		}
	}
}

// send writes one Delivery from conn to dst, now or after its delay.
func (p *Proxy) send(conn *net.UDPConn, d Delivery, dst netip.AddrPort) {
	if d.Delay <= 0 {
		_, _ = conn.WriteToUDPAddrPort(d.Data, dst)
		return
	}
	time.AfterFunc(d.Delay, func() {
		if !p.isClosed() {
			_, _ = conn.WriteToUDPAddrPort(d.Data, dst)
		}
	})
}
