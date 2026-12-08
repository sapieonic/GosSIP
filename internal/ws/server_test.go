package ws

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/signing"
)

const (
	testConsumer = "agency"
	testSecret   = "s3cret-for-tests"
	testCallID   = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"
)

// consumerServer is a fake consumer media endpoint: it verifies the signed upgrade with
// signing.Verifier and hands each accepted socket to the test.
type consumerServer struct {
	t        *testing.T
	srv      *httptest.Server
	verifier *signing.Verifier
	accepted chan *peer
	// noSubprotocol makes the server accept without selecting a sub-protocol.
	noSubprotocol bool
	// noPong suppresses pongs to the edge's pings.
	noPong bool

	mu      sync.Mutex
	headers http.Header
}

// peer is the server side of one socket. Its reader goroutine runs from accept, so control
// frames (pings, close) are handled; read frames come out on frames.
type peer struct {
	conn   *websocket.Conn
	frames chan peerFrame
}

type peerFrame struct {
	typ  websocket.MessageType
	data []byte
	err  error
}

func newConsumerServer(t *testing.T) *consumerServer {
	t.Helper()
	cs := &consumerServer{
		t:        t,
		verifier: signing.NewVerifier(testConsumer, []string{testSecret}),
		accepted: make(chan *peer, 4),
	}
	cs.srv = httptest.NewServer(http.HandlerFunc(cs.handle))
	t.Cleanup(cs.srv.Close)
	return cs
}

func (cs *consumerServer) handle(w http.ResponseWriter, r *http.Request) {
	if _, err := cs.verifier.VerifyRequest(r, ""); err != nil {
		http.Error(w, "signature rejected: "+err.Error(), http.StatusUnauthorized)
		return
	}
	cs.mu.Lock()
	cs.headers = r.Header.Clone()
	cs.mu.Unlock()
	opts := &websocket.AcceptOptions{}
	if !cs.noSubprotocol {
		opts.Subprotocols = []string{Subprotocol}
	}
	if cs.noPong {
		opts.OnPingReceived = func(context.Context, []byte) bool { return false }
	}
	c, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	p := &peer{conn: c, frames: make(chan peerFrame, 4096)}
	go p.read()
	cs.accepted <- p
}

func (p *peer) read() {
	defer close(p.frames)
	for {
		typ, data, err := p.conn.Read(context.Background())
		p.frames <- peerFrame{typ, data, err}
		if err != nil {
			return
		}
	}
}

func (cs *consumerServer) url() string { return "ws" + strings.TrimPrefix(cs.srv.URL, "http") }

func (cs *consumerServer) header(name string) string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.headers.Get(name)
}

func (cs *consumerServer) peer() *peer {
	cs.t.Helper()
	select {
	case p := <-cs.accepted:
		cs.t.Cleanup(func() { _ = p.conn.CloseNow() })
		return p
	case <-time.After(5 * time.Second):
		cs.t.Fatal("no socket accepted")
		return nil
	}
}

func testOptions() Options {
	return Options{
		Consumer:          testConsumer,
		Secrets:           []core.Secret{testSecret},
		CallID:            testCallID,
		AllowInsecureURLs: true,
	}
}

// dial opens a socket to cs and returns both ends.
func (cs *consumerServer) dial(opts Options) (*Conn, *peer) {
	cs.t.Helper()
	c, err := Dial(context.Background(), cs.url()+"/media/8812?token=abc", opts)
	if err != nil {
		cs.t.Fatal(err)
	}
	cs.t.Cleanup(func() { c.fail(ErrStopped); <-c.Done() })
	return c, cs.peer()
}

// next returns the next data frame the peer read.
func (p *peer) next(t *testing.T) peerFrame {
	t.Helper()
	select {
	case f, ok := <-p.frames:
		if !ok {
			t.Fatal("peer socket finished")
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("no frame from the edge")
		return peerFrame{}
	}
}

// gate is a net.Conn wrapper whose writes can be held, to simulate a consumer that does not
// read (TCP back-pressure) deterministically.
type gate struct {
	mu      sync.Mutex
	held    bool
	release chan struct{}
}

func newGate() *gate { return &gate{release: make(chan struct{})} }

func (g *gate) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.held {
		g.held = true
		g.release = make(chan struct{})
	}
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		g.held = false
		close(g.release)
	}
}

type gatedConn struct {
	net.Conn
	g         *gate
	writing   chan struct{} // signalled when a write is waiting at a held gate
	closed    chan struct{}
	closeOnce sync.Once
}

// Close unblocks a held write, as closing a real socket does.
func (c *gatedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *gatedConn) Write(b []byte) (int, error) {
	c.g.mu.Lock()
	held := c.g.held
	c.g.mu.Unlock()
	if held {
		select {
		case c.writing <- struct{}{}:
		default:
		}
	}
	c.g.mu.Lock()
	held, release := c.g.held, c.g.release
	c.g.mu.Unlock()
	if held {
		select {
		case <-release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(b)
}

// gatedClient returns an HTTP client whose connections write through g, and a channel that
// is signalled when a write is held at the gate.
func gatedClient(g *gate) (*http.Client, chan struct{}) {
	writing := make(chan struct{}, 1)
	d := &net.Dialer{}
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &gatedConn{Conn: c, g: g, writing: writing, closed: make(chan struct{})}, nil
	}}
	return &http.Client{Transport: tr}, writing
}
