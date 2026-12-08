package sip

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
)

// Test addresses: the stack and the allowed trunk live on 127.0.0.1; an
// unknown peer uses 127.0.0.2 (Linux routes all of 127.0.0.0/8 to lo).
var (
	loopback = netip.MustParseAddr("127.0.0.1")
	stranger = netip.MustParseAddr("127.0.0.2")
	extIP    = netip.MustParseAddr("203.0.113.10")
)

type drop struct {
	ip        netip.Addr
	transport Transport
	reason    string
}

type dropLog struct {
	mu    sync.Mutex
	drops []drop
}

func (d *dropLog) add(ip netip.Addr, t Transport, reason string) {
	d.mu.Lock()
	d.drops = append(d.drops, drop{ip, t, reason})
	d.mu.Unlock()
}

func (d *dropLog) snapshot() []drop {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]drop(nil), d.drops...)
}

// waitFor polls cond for up to 2 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type testStack struct {
	*Stack
	filter *netguard.SourceFilter
	drops  *dropLog
}

func newTestStack(t *testing.T, mod func(*Config)) *testStack {
	t.Helper()
	f := netguard.NewSourceFilter(netguard.Limits{})
	f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	d := &dropLog{}
	cfg := Config{
		BindIP:     loopback,
		ExternalIP: extIP,
		Filter:     f,
		OnDrop:     d.add,
		Logger:     testLogger(t),
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return &testStack{Stack: s, filter: f, drops: d}
}

// --- raw UDP peer ---

type udpPeer struct {
	t    *testing.T
	conn *net.UDPConn
}

func newUDPPeer(t *testing.T, ip netip.Addr) *udpPeer {
	t.Helper()
	c, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
	if err != nil {
		t.Fatalf("peer listen: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &udpPeer{t: t, conn: c}
}

func (p *udpPeer) addr() netip.AddrPort { return p.conn.LocalAddr().(*net.UDPAddr).AddrPort() }

func (p *udpPeer) send(to netip.AddrPort, msg string) {
	p.t.Helper()
	if _, err := p.conn.WriteToUDPAddrPort([]byte(msg), to); err != nil {
		p.t.Fatalf("peer send: %v", err)
	}
}

// recv returns the next message, or nil after timeout.
func (p *udpPeer) recv(timeout time.Duration) (siplib.Message, netip.AddrPort) {
	p.t.Helper()
	buf := make([]byte, 65535)
	_ = p.conn.SetReadDeadline(time.Now().Add(timeout))
	n, from, err := p.conn.ReadFromUDPAddrPort(buf)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, netip.AddrPort{}
		}
		p.t.Fatalf("peer read: %v", err)
	}
	m, err := ParseMessage(buf[:n])
	if err != nil {
		p.t.Fatalf("peer parse %q: %v", buf[:n], err)
	}
	return m, from
}

func (p *udpPeer) mustRecv() (siplib.Message, netip.AddrPort) {
	p.t.Helper()
	m, from := p.recv(2 * time.Second)
	if m == nil {
		p.t.Fatal("peer: no message")
	}
	return m, from
}

func (p *udpPeer) mustResponse(code int) *siplib.Response {
	p.t.Helper()
	m, _ := p.mustRecv()
	res, ok := m.(*siplib.Response)
	if !ok || res.StatusCode != code {
		p.t.Fatalf("got %s, want response %d", m.(interface{ Short() string }).Short(), code)
	}
	return res
}

// --- raw TCP peer helpers ---

// readStreamMessage reads one SIP message from r (headers, then
// Content-Length bytes of body).
func readStreamMessage(r *bufio.Reader) (siplib.Message, error) {
	var b strings.Builder
	clen := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		b.WriteString(line)
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if b.Len() == len(line) { // keep-alive CRLF before a message
				b.Reset()
				continue
			}
			break
		}
		if name, val, ok := strings.Cut(trimmed, ":"); ok {
			if n := strings.ToLower(strings.TrimSpace(name)); n == "content-length" || n == "l" {
				clen, _ = strconv.Atoi(strings.TrimSpace(val))
			}
		}
	}
	body := make([]byte, clen)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	b.Write(body)
	return ParseMessage([]byte(b.String()))
}

// --- message builders ---

type reqOpts struct {
	method    string
	transport string // UDP or TCP
	from      netip.AddrPort
	callID    string
	branch    string
	cseq      int
	cseqMeth  string // defaults to method
	toTag     string
	maxFwd    string
	extra     string // extra header lines, each ending in \r\n
	body      string
}

func buildRequest(o reqOpts) string {
	if o.transport == "" {
		o.transport = "UDP"
	}
	if o.callID == "" {
		o.callID = "call-" + siplib.GenerateTagN(8)
	}
	if o.branch == "" {
		o.branch = siplib.GenerateBranch()
	}
	if o.cseq == 0 {
		o.cseq = 1
	}
	if o.cseqMeth == "" {
		o.cseqMeth = o.method
	}
	if o.maxFwd == "" {
		o.maxFwd = "70"
	}
	to := "<sip:gossip@127.0.0.1>"
	if o.toTag != "" {
		to += ";tag=" + o.toTag
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s sip:gossip@127.0.0.1 SIP/2.0\r\n", o.method)
	fmt.Fprintf(&b, "Via: SIP/2.0/%s %s;branch=%s;rport\r\n", o.transport, o.from, o.branch)
	fmt.Fprintf(&b, "From: <sip:+919800000000@127.0.0.1>;tag=trunk1\r\n")
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", o.callID)
	fmt.Fprintf(&b, "CSeq: %d %s\r\n", o.cseq, o.cseqMeth)
	fmt.Fprintf(&b, "Max-Forwards: %s\r\n", o.maxFwd)
	fmt.Fprintf(&b, "Contact: <sip:trunk@%s>\r\n", o.from)
	b.WriteString(o.extra)
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(o.body), o.body)
	return b.String()
}

// respondTo renders a response to req (copying Via, From, To, Call-ID,
// CSeq) with extra header lines.
func respondTo(req *siplib.Request, code int, reason, toTag string, extra ...siplib.Header) string {
	res := siplib.NewResponseFromRequest(req, code, reason, nil)
	if toTag != "" {
		if to := res.To(); to != nil {
			to.Params.Add("tag", toTag)
		}
	}
	for _, h := range extra {
		res.AppendHeader(h)
	}
	return res.String()
}

// testLogger discards logs unless SIP_TEST_LOG is set.
func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(logWriter(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}
