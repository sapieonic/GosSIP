package netem

import (
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Conn is a net.PacketConn whose writes go through an "out" Link and whose reads come
// through an "in" Link. Delayed packets are delivered by timers; packets of a closed
// Conn are discarded. Read deadlines are honoured; write deadlines are passed to the
// underlying connection.
type Conn struct {
	pc      net.PacketConn
	out, in *Link

	rx       chan packet
	closed   chan struct{}
	isClosed atomic.Bool
	once     sync.Once

	dlMu     sync.Mutex
	deadline time.Time
	dlChange chan struct{}
}

type packet struct {
	data []byte
	from net.Addr
}

// Wrap starts a reader on pc and returns the impaired connection. A nil Link passes that
// direction through unchanged. Closing the Conn closes pc.
func Wrap(pc net.PacketConn, out, in *Link) *Conn {
	c := &Conn{
		pc: pc, out: out, in: in,
		rx:       make(chan packet, 4096),
		closed:   make(chan struct{}),
		dlChange: make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// Out and In return the two Links (possibly nil).
func (c *Conn) Out() *Link { return c.out }

// In returns the read-side Link.
func (c *Conn) In() *Link { return c.in }

func (c *Conn) readLoop() {
	buf := make([]byte, 65536)
	for {
		n, from, err := c.pc.ReadFrom(buf)
		if err != nil {
			if c.isClosed.Load() {
				return
			}
			if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			// A permanent error: report it as a close.
			_ = c.Close()
			return
		}
		for _, d := range c.in.Process(buf[:n], time.Now()) {
			p := packet{data: d.Data, from: from}
			if d.Delay <= 0 {
				c.push(p)
				continue
			}
			time.AfterFunc(d.Delay, func() { c.push(p) })
		}
	}
}

func (c *Conn) push(p packet) {
	if c.isClosed.Load() {
		return
	}
	select {
	case c.rx <- p:
	case <-c.closed:
	default: // receive buffer overflow: dropped like a full socket buffer
	}
}

// ReadFrom implements net.PacketConn.
func (c *Conn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		if n, from, again, err := c.readOnce(b); !again {
			return n, from, err
		}
	}
}

// readOnce waits for a packet until the current deadline; again reports that the
// deadline changed while waiting.
func (c *Conn) readOnce(b []byte) (n int, from net.Addr, again bool, err error) {
	c.dlMu.Lock()
	dl, change := c.deadline, c.dlChange
	c.dlMu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		wait := time.Until(dl)
		if wait <= 0 {
			return 0, nil, false, os.ErrDeadlineExceeded
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case p := <-c.rx:
		return copy(b, p.data), p.from, false, nil
	case <-c.closed:
		return 0, nil, false, net.ErrClosed
	case <-timeout:
		return 0, nil, false, os.ErrDeadlineExceeded
	case <-change:
		return 0, nil, true, nil
	}
}

// WriteTo implements net.PacketConn. It reports the whole packet as written even when the
// Link drops it, as a real network would.
func (c *Conn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.isClosed.Load() {
		return 0, net.ErrClosed
	}
	for _, d := range c.out.Process(b, time.Now()) {
		if d.Delay <= 0 {
			_, _ = c.pc.WriteTo(d.Data, addr)
			continue
		}
		data := d.Data
		time.AfterFunc(d.Delay, func() {
			if !c.isClosed.Load() {
				_, _ = c.pc.WriteTo(data, addr)
			}
		})
	}
	return len(b), nil
}

// Close implements net.PacketConn.
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		c.isClosed.Store(true)
		close(c.closed)
		err = c.pc.Close()
	})
	return err
}

// LocalAddr implements net.PacketConn.
func (c *Conn) LocalAddr() net.Addr { return c.pc.LocalAddr() }

// SetDeadline implements net.PacketConn.
func (c *Conn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.pc.SetWriteDeadline(t)
}

// SetReadDeadline implements net.PacketConn.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.deadline = t
	close(c.dlChange)
	c.dlChange = make(chan struct{})
	c.dlMu.Unlock()
	return nil
}

// SetWriteDeadline implements net.PacketConn.
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.pc.SetWriteDeadline(t) }
