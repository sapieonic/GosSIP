package sip

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/netguard"
)

func TestURIUser(t *testing.T) {
	t.Parallel()
	tests := []struct {
		uri, want string
	}{
		{"sip:+919800000000@carrier.example;user=phone", "+919800000000"},
		{"sips:alice@example.com", "alice"},
		{"sip:carrier.example", ""},
		{"tel:+919800000001", "+919800000001"},
		{"tel:+919800000001;cpc=ordinary;npdi", "+919800000001"},
		{"TEL:08000000001;phone-context=+91", "08000000001"},
		{"sip:%2B919800000002@carrier.example", "+919800000002"},
		{"sip:%2b91%2D98%2000000003@carrier.example", "+91-98 00000003"},
		{"tel:%2B919800000004", "+919800000004"},
		{"sip:bad%zz@carrier.example", "bad%zz"},
	}
	for _, tt := range tests {
		var u siplib.Uri
		if err := siplib.ParseUri(tt.uri, &u); err != nil {
			t.Fatalf("%s: %v", tt.uri, err)
		}
		if got := URIUser(u); got != tt.want {
			t.Errorf("URIUser(%s) = %q, want %q", tt.uri, got, tt.want)
		}
		if strings.HasPrefix(tt.want, "+91") {
			if n, ok := ParseNumber(URIUser(u), FormatE164Plus, "91"); !ok || !strings.HasPrefix(n, "+9198") {
				t.Errorf("ParseNumber(URIUser(%s)) = %q, %v", tt.uri, n, ok)
			}
		}
	}
}

// A From with a tel: URI and no P-Asserted-Identity is still the caller
// (carriers that send tel: in From would otherwise be anonymous).
func TestCallerIDTelFrom(t *testing.T) {
	t.Parallel()
	raw := "INVITE tel:+918000000001 SIP/2.0\r\nVia: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bK1\r\n" +
		"From: \"Bob\" <tel:+919800000009;cpc=ordinary>;tag=1\r\nTo: <tel:+918000000001>\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n"
	m, err := ParseMessage([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := CallerID(m.(*siplib.Request))
	if want := (Identity{User: "+919800000009", Display: "Bob", Header: "From"}); !ok || got != want {
		t.Errorf("CallerID = %+v, %v; want %+v", got, ok, want)
	}
	// An anonymous tel From without a number is no identity.
	raw = strings.Replace(raw, "<tel:+919800000009;cpc=ordinary>", "<sip:anonymous.invalid>", 1)
	m, _ = ParseMessage([]byte(raw))
	if got, ok := CallerID(m.(*siplib.Request)); ok {
		t.Errorf("CallerID = %+v for a From without a user", got)
	}
}

// TestParseMessageForms pins how received messages are read: header names
// in any case and compact forms, several Via (separate and comma-joined),
// IPv6 and tel: Request-URIs, folded lines; and what is refused before any
// handler sees it: CSeq at or above 2^31 (RFC 3261 §8.1.1.5), negative or
// overlong Content-Length, a non-numeric Max-Forwards.
func TestParseMessageForms(t *testing.T) {
	t.Parallel()
	base := func(rl, extra string) string {
		return rl + "\r\nVia: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bKa\r\nFrom: <sip:a@x>;tag=1\r\nTo: <sip:b@y>\r\n" +
			"Call-ID: c1\r\nCSeq: 1 INVITE\r\nMax-Forwards: 70\r\n" + extra + "Content-Length: 0\r\n\r\n"
	}
	inv := base("INVITE sip:b@y SIP/2.0", "")
	ok := []struct {
		name  string
		raw   string
		check func(*siplib.Request) bool
	}{
		{"multiple Via", base("INVITE sip:b@y SIP/2.0", "Via: SIP/2.0/UDP 5.6.7.8;branch=z9hG4bKb, SIP/2.0/TCP 9.9.9.9;branch=z9hG4bKc\r\n"),
			func(r *siplib.Request) bool { return len(r.GetHeaders("Via")) == 3 && r.Via().Host == "1.2.3.4" }},
		{"IPv6 Request-URI", base("INVITE sip:b@[2001:db8::1]:5060 SIP/2.0", ""),
			func(r *siplib.Request) bool { return r.Recipient.Host == "[2001:db8::1]" && r.Recipient.Port == 5060 }},
		{"IPv6 Via", strings.Replace(inv, "1.2.3.4:5060", "[2001:db8::2]:5060", 1),
			func(r *siplib.Request) bool { return r.Via().Host == "2001:db8::2" || r.Via().Host == "[2001:db8::2]" }},
		{"tel Request-URI", base("INVITE tel:+919812345678 SIP/2.0", ""),
			func(r *siplib.Request) bool { return URIUser(r.Recipient) == "+919812345678" }},
		{"lower-case names", strings.NewReplacer("Call-ID", "call-id", "CSeq", "CSEQ", "From", "fRoM").Replace(inv),
			func(r *siplib.Request) bool { return r.CallID() != nil && r.CSeq() != nil && r.From() != nil }},
		{"compact forms", "INVITE sip:b@y SIP/2.0\r\nv: SIP/2.0/UDP 1.2.3.4;branch=z9hG4bKa\r\nf: <sip:a@x>;tag=1\r\nt: <sip:b@y>\r\n" +
			"i: c1\r\nCSeq: 1 INVITE\r\nm: <sip:a@1.2.3.4>\r\nk: timer\r\nl: 0\r\n\r\n",
			func(r *siplib.Request) bool {
				return r.Via() != nil && r.From() != nil && r.To() != nil && r.CallID() != nil && r.Contact() != nil &&
					HasOptionTag(r, HeaderSupported, "timer")
			}},
		{"folded header", base("INVITE sip:b@y SIP/2.0", "Subject: hello\r\n world\r\n"),
			func(r *siplib.Request) bool { return r.CallID().Value() == "c1" }},
		{"Contact without user", base("INVITE sip:y SIP/2.0", "Contact: <sip:1.2.3.4:5070>\r\n"),
			func(r *siplib.Request) bool {
				return r.Contact().Address.User == "" && r.Contact().Address.Port == 5070
			}},
		{"CSeq 2^31-1", strings.Replace(inv, "CSeq: 1", "CSeq: 2147483647", 1),
			func(r *siplib.Request) bool { return r.CSeq().SeqNo == 1<<31-1 }},
		{"Max-Forwards 0 parses (483 is the handler's)", strings.Replace(inv, "Max-Forwards: 70", "Max-Forwards: 0", 1),
			func(r *siplib.Request) bool { return r.MaxForwards().Val() == 0 }},
	}
	for _, tt := range ok {
		m, err := ParseMessage([]byte(tt.raw))
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		r, isReq := m.(*siplib.Request)
		if !isReq || !tt.check(r) {
			t.Errorf("%s: parsed as\n%s", tt.name, m.String())
		}
		if rec := exercise(m); rec != nil {
			t.Errorf("%s: accessor panic %v", tt.name, rec)
		}
	}
	bad := map[string]string{
		"CSeq 2^31":                 strings.Replace(inv, "CSeq: 1", "CSeq: 2147483648", 1),
		"CSeq 2^32":                 strings.Replace(inv, "CSeq: 1", "CSeq: 4294967296", 1),
		"CSeq negative":             strings.Replace(inv, "CSeq: 1", "CSeq: -1", 1),
		"Content-Length < 0":        strings.Replace(inv, "Content-Length: 0", "Content-Length: -5", 1),
		"body shorter":              strings.Replace(inv, "Content-Length: 0", "Content-Length: 50", 1),
		"Max-Forwards not a number": strings.Replace(inv, "Max-Forwards: 70", "Max-Forwards: x", 1),
	}
	for name, raw := range bad {
		if _, err := ParseMessage([]byte(raw)); err == nil || errors.Is(err, ErrParserPanic) {
			t.Errorf("%s: err = %v, want a parse error", name, err)
		}
	}
}

// --- TCP accept loop ---

type scriptedListener struct {
	mu    sync.Mutex
	steps []any // error or net.Conn
	calls int
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if len(l.steps) == 0 {
		return nil, net.ErrClosed
	}
	s := l.steps[0]
	l.steps = l.steps[1:]
	if err, ok := s.(error); ok {
		return nil, err
	}
	return s.(net.Conn), nil
}

func (*scriptedListener) Close() error   { return nil }
func (*scriptedListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5060} }

// tcpPair returns a connected pair of TCP connections on loopback.
func tcpPair(t *testing.T) (server, client net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	client, err = net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err = ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	return server, client
}

func acceptStack(mod func(*netguard.SourceFilter)) *Stack {
	f := netguard.NewSourceFilter(netguard.Limits{})
	f.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	if mod != nil {
		mod(f)
	}
	cfg := Config{BindIP: loopback, ExternalIP: extIP, Filter: f}
	cfg.withDefaults()
	return &Stack{cfg: cfg, conns: connLimiter{maxPerIP: cfg.MaxTCPConnsPerIP, max: cfg.MaxTCPConns}}
}

// TestFilterListenerAcceptErrors: sipgo stops serving TCP on the first
// error Accept returns, so temporary errors (EMFILE, timeouts) are retried
// with back-off and only fatal ones are returned.
func TestFilterListenerAcceptErrors(t *testing.T) {
	t.Parallel()
	server, _ := tcpPair(t)
	emfile := &net.OpError{Op: "accept", Net: "tcp", Err: &osSyscallErr{errno: syscall.EMFILE}}
	sl := &scriptedListener{steps: []any{emfile, timeoutError{}, emfile, server}}
	l := &filterListener{Listener: sl, s: acceptStack(nil)}
	start := time.Now()
	c, err := l.Accept()
	if err != nil {
		t.Fatalf("Accept = %v", err)
	}
	if _, ok := c.(*streamConn); !ok || sl.calls != 4 {
		t.Errorf("Accept returned %T after %d calls", c, sl.calls)
	}
	if d := time.Since(start); d < 5*time.Millisecond+10*time.Millisecond+20*time.Millisecond {
		t.Errorf("no back-off between retries: %v", d)
	}
	_ = c.Close()

	fatal := errors.New("accept: invalid argument")
	l = &filterListener{Listener: &scriptedListener{steps: []any{fatal}}, s: acceptStack(nil)}
	if _, err := l.Accept(); !errors.Is(err, fatal) {
		t.Errorf("fatal error: Accept = %v", err)
	}
	l = &filterListener{Listener: &scriptedListener{}, s: acceptStack(nil)}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("closed: Accept = %v", err)
	}
}

// A connection from a source that fails the check is closed and Accept
// moves on to the next one.
func TestFilterListenerSkipsRefusedSource(t *testing.T) {
	t.Parallel()
	refused, refusedPeer := tcpPair(t)
	good, _ := tcpPair(t)
	var filter *netguard.SourceFilter
	s := acceptStack(func(f *netguard.SourceFilter) { filter = f; f.Update(nil) })
	sl := &scriptedListener{steps: []any{refused}}
	l := &filterListener{Listener: sl, s: s}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept = %v", err)
	}
	_ = refusedPeer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := refusedPeer.Read(make([]byte, 1)); err == nil {
		t.Error("refused connection still open")
	}
	filter.Update([]netip.Prefix{netip.PrefixFrom(loopback, 32)})
	sl.steps = []any{good}
	if c, err := l.Accept(); err != nil || c == nil {
		t.Fatalf("Accept = %v, %v", c, err)
	}
}

type osSyscallErr struct{ errno syscall.Errno }

func (e *osSyscallErr) Error() string   { return e.errno.Error() }
func (e *osSyscallErr) Temporary() bool { return e.errno.Temporary() }
func (e *osSyscallErr) Unwrap() error   { return e.errno }

// SetDeadline clamps the read side to the first-message deadline like
// SetReadDeadline does, until a first message arrived.
func TestStreamConnSetDeadlineClamped(t *testing.T) {
	t.Parallel()
	server, client := tcpPair(t)
	s := acceptStack(nil)
	s.cfg.TCPFirstMessageTimeout = 50 * time.Millisecond
	c := (&filterListener{s: s}).admit(server)
	if c == nil {
		t.Fatal("admit refused")
	}
	if err := c.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() || time.Since(start) > 5*time.Second {
		t.Errorf("Read = %v after %v, want the first-message timeout", err, time.Since(start))
	}
	_ = client
	_ = c.Close()
	_ = c.Close() // idempotent release
	if s.conns.open() != 0 {
		t.Errorf("%d connections counted after Close", s.conns.open())
	}
}

func TestAddrAndStreamKeyOfOtherAddrs(t *testing.T) {
	t.Parallel()
	if a := addrOf(&net.UnixAddr{Name: "x"}); a.IsValid() {
		t.Errorf("addrOf(unix) = %v", a)
	}
	if a := addrOf(&net.UDPAddr{IP: net.ParseIP("::ffff:1.2.3.4"), Port: 1}); a != netip.MustParseAddr("1.2.3.4") {
		t.Errorf("addrOf(mapped) = %v", a)
	}
	if _, ok := streamKeyOf(&net.UDPAddr{}, &net.TCPAddr{}); ok {
		t.Error("streamKeyOf(udp, tcp) ok")
	}
}

// A TCP read whose addresses are not TCP addresses (a wrapped transport)
// is framed on its own: allowed sources pass, others close the connection.
func TestReadFilterNonTCPAddrs(t *testing.T) {
	t.Parallel()
	s := acceptStack(nil)
	opts := buildRequest(reqOpts{method: "OPTIONS", transport: "TCP", from: netip.MustParseAddrPort("127.0.0.1:5999")})
	p := siplib.TransportReadProps{Transport: "TCP", LocalAddr: &net.UnixAddr{Name: "a"}, RemoteAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5999}}
	if out, err := s.readFilter(p, []byte(opts)); err != nil || len(out) == 0 {
		t.Errorf("allowed: %d bytes, %v", len(out), err)
	}
	p.RemoteAddr = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5999}
	if _, err := s.readFilter(p, []byte(opts)); !errors.Is(err, errDropped) {
		t.Errorf("refused: %v", err)
	}
}
