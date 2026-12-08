package simtrunk

import (
	"bytes"
	"errors"
	"net"
	"strconv"
	"sync"
)

// The trunk wraps every socket it hands to sipgo so that it can record each
// SIP message it sends, including the ones sipgo sends on its own (100 Trying
// after 200 ms, 487 and 200 to CANCEL, retransmissions). Received messages are
// recorded in the read filter (filter.go), which sees each message before
// sipgo parses it.

// recordingPacketConn records every datagram written to it.
type recordingPacketConn struct {
	net.PacketConn
	t *Trunk
}

// Writes are recorded before they reach the socket, so that the log keeps
// causal order (a reply can never be logged before what caused it).

func (c *recordingPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	m := c.t.recordRaw(DirOut, "UDP", c.LocalAddr().String(), addr.String(), b, false)
	n, err := c.PacketConn.WriteTo(b, addr)
	if err != nil {
		c.t.recordSendError(m.Seq, err)
	}
	return n, err
}

// tcpListener accepts real connections and also hands out connections the
// trunk dialled itself (for calls it places towards the service), so that
// sipgo serves both kinds the same way and every write is recorded.
type tcpListener struct {
	net.Listener
	t        *Trunk
	accepted chan acceptResult
	injected chan *injectedConn
	closed   chan struct{}
	once     sync.Once

	mu   sync.Mutex
	prev *injectedConn // last injected conn handed to sipgo
}

type acceptResult struct {
	conn net.Conn
	err  error
}

type injectedConn struct {
	conn *recordingConn
	// served is closed once sipgo has registered the connection in its pool,
	// which is when it calls Accept again.
	served chan struct{}
}

func newTCPListener(l net.Listener, t *Trunk) *tcpListener {
	tl := &tcpListener{
		Listener: l,
		t:        t,
		accepted: make(chan acceptResult),
		injected: make(chan *injectedConn),
		closed:   make(chan struct{}),
	}
	go tl.acceptLoop()
	return tl
}

func (l *tcpListener) acceptLoop() {
	for {
		c, err := l.Listener.Accept()
		select {
		case l.accepted <- acceptResult{conn: c, err: err}:
		case <-l.closed:
			if c != nil {
				_ = c.Close()
			}
			return
		}
		if err != nil {
			return
		}
	}
}

// Accept implements net.Listener.
func (l *tcpListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.prev != nil {
		close(l.prev.served)
		l.prev = nil
	}
	l.mu.Unlock()
	select {
	case r := <-l.accepted:
		if r.err != nil {
			return nil, r.err
		}
		return l.t.wrapTCP(r.conn), nil
	case ic := <-l.injected:
		l.mu.Lock()
		l.prev = ic
		l.mu.Unlock()
		return ic.conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *tcpListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

// inject hands a dialled connection to sipgo and waits until it is pooled.
func (l *tcpListener) inject(c *recordingConn) error {
	ic := &injectedConn{conn: c, served: make(chan struct{})}
	select {
	case l.injected <- ic:
	case <-l.closed:
		return net.ErrClosed
	}
	select {
	case <-ic.served:
		return nil
	case <-l.closed:
		return net.ErrClosed
	}
}

// recordingConn records every write, and re-frames reads so that each Read
// returns exactly one SIP message when possible. That lets the read filter
// record and drop whole messages on TCP as it does on UDP.
type recordingConn struct {
	net.Conn
	t       *Trunk
	pending []byte
	closed  chan struct{}
	once    sync.Once
}

func (c *recordingConn) Write(b []byte) (int, error) {
	seq := 0
	if len(bytes.TrimSpace(b)) > 0 { // not a keep-alive
		seq = c.t.recordRaw(DirOut, "TCP", c.LocalAddr().String(), c.RemoteAddr().String(), b, false).Seq
	}
	n, err := c.Conn.Write(b)
	if err != nil && seq > 0 {
		c.t.recordSendError(seq, err)
	}
	return n, err
}

func (c *recordingConn) Read(b []byte) (int, error) {
	for {
		if n := frameLength(c.pending); n > 0 {
			if n > len(b) {
				// Larger than the caller's buffer: pass the bytes through.
				n = copy(b, c.pending)
			} else {
				copy(b, c.pending[:n])
			}
			c.pending = c.pending[n:]
			return n, nil
		}
		buf := make([]byte, 65535)
		n, err := c.Conn.Read(buf)
		if n > 0 {
			c.pending = append(c.pending, buf[:n]...)
			continue
		}
		if err != nil {
			if len(c.pending) > 0 {
				n = copy(b, c.pending)
				c.pending = c.pending[n:]
				return n, nil
			}
			return 0, err
		}
	}
}

func (c *recordingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// frameLength returns the length of the first complete SIP message (or of a
// leading CRLF keep-alive) in b, or 0 when more bytes are needed.
func frameLength(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	// Keep-alive CRLFs between messages.
	i := 0
	for i < len(b) && (b[i] == '\r' || b[i] == '\n') {
		i++
	}
	if i > 0 {
		return i
	}
	end := bytes.Index(b, []byte("\r\n\r\n"))
	if end < 0 {
		return 0
	}
	headerEnd := end + 4
	cl, err := contentLength(b[:end])
	if err != nil {
		// Unparseable: hand everything over and let sipgo reject it.
		return len(b)
	}
	if len(b) < headerEnd+cl {
		return 0
	}
	return headerEnd + cl
}

var errNoContentLength = errors.New("no Content-Length")

func contentLength(head []byte) (int, error) {
	for line := range bytes.SplitSeq(head, []byte("\r\n")) {
		name, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		name = bytes.TrimSpace(name)
		if bytes.EqualFold(name, []byte("Content-Length")) || bytes.EqualFold(name, []byte("l")) {
			n, err := strconv.Atoi(string(bytes.TrimSpace(value)))
			if err != nil || n < 0 {
				return 0, errNoContentLength
			}
			return n, nil
		}
	}
	return 0, nil
}

func (t *Trunk) wrapTCP(c net.Conn) *recordingConn {
	rc := &recordingConn{Conn: c, t: t, closed: make(chan struct{})}
	t.mu.Lock()
	t.tcpConns[c.RemoteAddr().String()] = rc
	t.mu.Unlock()
	go func() {
		<-rc.closed
		t.mu.Lock()
		if t.tcpConns[c.RemoteAddr().String()] == rc {
			delete(t.tcpConns, c.RemoteAddr().String())
		}
		t.mu.Unlock()
	}()
	return rc
}
