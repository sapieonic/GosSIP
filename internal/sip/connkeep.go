package sip

import (
	"net/netip"
	"sync"
	"time"
)

// TCP connections that carry a live dialog are exempt from TCPIdleTimeout
// (Config.ConnInUse). sipgo arms a read deadline of now + TCPIdleTimeout
// before every read and closes the connection when it fires; a call whose
// trunk sends nothing in-dialog (OPTIONS off, no session refresh) would lose
// its connection, and the dialog layer then ends the call with
// transport_error. The keeper pushes the pending read deadline forward on
// such connections a few times per idle period, so it never fires while
// the dialog lives; once the dialog is gone the connection idles out as
// before. Setting a read deadline also applies to a Read already blocked
// (net.Conn), so nothing in sipgo has to change.

// keepsPerIdle is how many times per TCPIdleTimeout the keeper runs.
const keepsPerIdle = 3

// tcpPeers is the set of remote addresses of TCP connections the stack has
// read from. An entry is dropped once sipgo's pool no longer holds a
// connection to it; seq tells the keeper whether a read refreshed an entry
// after it looked, so a new connection to the same address is not dropped.
type tcpPeers struct {
	mu  sync.Mutex
	m   map[netip.AddrPort]uint64
	seq uint64
}

// seen records a read from remote.
func (p *tcpPeers) seen(remote netip.AddrPort) {
	p.mu.Lock()
	if p.m == nil {
		p.m = make(map[netip.AddrPort]uint64)
	}
	p.seq++
	p.m[remote] = p.seq
	p.mu.Unlock()
}

type peerSeq struct {
	addr netip.AddrPort
	seq  uint64
}

func (p *tcpPeers) snapshot() []peerSeq {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]peerSeq, 0, len(p.m))
	for a, s := range p.m {
		out = append(out, peerSeq{a, s})
	}
	return out
}

// drop removes e unless a read refreshed it since the snapshot.
func (p *tcpPeers) drop(e peerSeq) {
	p.mu.Lock()
	if p.m[e.addr] == e.seq {
		delete(p.m, e.addr)
	}
	p.mu.Unlock()
}

func (p *tcpPeers) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.m)
}

// peerOf returns the remote address of a TCP read as the pool and the
// dialog layer spell it (plain IPv4).
func peerOf(key streamKey) netip.AddrPort {
	return netip.AddrPortFrom(key.remote.Addr().Unmap(), key.remote.Port())
}

// keepConnsInUse runs the keeper until the stack closes.
func (s *Stack) keepConnsInUse() {
	t := time.NewTicker(max(s.cfg.TCPIdleTimeout/keepsPerIdle, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-s.closing:
			return
		case <-t.C:
			s.extendConnsInUse(time.Now())
		}
	}
}

// deadlineSetter is the part of a sipgo TCP connection the keeper uses.
type deadlineSetter interface {
	SetReadDeadline(time.Time) error
}

// extendConnsInUse moves the read deadline of every open TCP connection
// whose peer Config.ConnInUse names to now + TCPIdleTimeout, and forgets
// peers without an open connection.
func (s *Stack) extendConnsInUse(now time.Time) {
	pool := s.ua.TransportLayer().Pool(TCP.Network())
	if pool == nil {
		return
	}
	for _, e := range s.peers.snapshot() {
		c := pool.Get(e.addr.String())
		if c == nil {
			s.peers.drop(e)
			continue
		}
		if s.cfg.ConnInUse(e.addr) {
			if d, ok := c.(deadlineSetter); ok {
				_ = d.SetReadDeadline(now.Add(s.cfg.TCPIdleTimeout))
			}
		}
		_, _ = c.TryClose() // Get took a reference; the read loop and idle hold theirs
	}
}
