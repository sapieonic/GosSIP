package egress

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeDNS answers A and AAAA queries from a table, over UDP on loopback.
type fakeDNS struct {
	conn    *net.UDPConn
	records map[string][]netip.Addr // lower-case FQDN with the trailing dot
}

func newFakeDNS(t *testing.T, records map[string][]netip.Addr) *fakeDNS {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDNS{conn: c, records: records}
	t.Cleanup(func() { _ = c.Close() })
	go d.serve()
	return d
}

func (d *fakeDNS) serve() {
	buf := make([]byte, 1500)
	for {
		n, from, err := d.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if res := d.answer(buf[:n]); res != nil {
			_, _ = d.conn.WriteToUDPAddrPort(res, from)
		}
	}
}

// answer builds the response to one query (RFC 1035 §4.1).
func (d *fakeDNS) answer(q []byte) []byte {
	if len(q) < 12 {
		return nil
	}
	i := 12
	var labels []string
	for i < len(q) && q[i] != 0 {
		l := int(q[i])
		if i+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[i+1:i+1+l]))
		i += 1 + l
	}
	if i+5 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[i+1:])
	question := q[12 : i+5]
	name := strings.ToLower(strings.Join(labels, ".")) + "."
	var ans [][]byte
	for _, a := range d.records[name] {
		switch {
		case qtype == 1 && a.Is4():
			ans = append(ans, a.AsSlice())
		case qtype == 28 && a.Is6():
			ans = append(ans, a.AsSlice())
		}
	}
	out := make([]byte, 12, 512)
	copy(out, q[:2])                            // ID
	binary.BigEndian.PutUint16(out[2:], 0x8180) // response, RD, RA
	binary.BigEndian.PutUint16(out[4:], 1)
	binary.BigEndian.PutUint16(out[6:], uint16(len(ans)))
	if _, ok := d.records[name]; !ok {
		out[3] |= 3 // NXDOMAIN
	}
	out = append(out, question...)
	for _, rdata := range ans {
		rr := []byte{0xC0, 12, 0, byte(qtype), 0, 1, 0, 0, 0, 60, 0, byte(len(rdata))}
		out = append(out, rr...)
		out = append(out, rdata...)
	}
	return out
}

func (d *fakeDNS) resolver() *net.Resolver {
	addr := d.conn.LocalAddr().String()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var nd net.Dialer
		return nd.DialContext(ctx, "udp", addr)
	}}
}

// TestDialerMixedDNSAnswers: the check runs on every resolved address at
// connect time, so a name resolving to a mix of refused and allowed
// addresses connects only to an allowed one, and a name resolving only to
// refused ones (metadata, loopback, IPv4-mapped loopback: DNS rebinding)
// fails with the refusal.
func TestDialerMixedDNSAnswers(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	dns := newFakeDNS(t, map[string][]netip.Addr{
		"mixed.test.":    {netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("100.100.100.200"), netip.MustParseAddr("127.0.0.1")},
		"metadata.test.": {netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("fd00:ec2::254")},
		"mapped.test.":   {netip.MustParseAddr("::ffff:127.0.0.1")},
		"rebound.test.":  {netip.MustParseAddr("127.0.0.1")},
	})
	dial := func(p Policy, host string) (net.Conn, error) {
		d := p.Dialer()
		d.Resolver = dns.resolver()
		d.Timeout = 5 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	}

	c, err := dial(Policy{AllowLoopback: true}, "mixed.test")
	if err != nil {
		t.Fatalf("mixed answers: %v", err)
	}
	if got := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr(); got != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("connected to %v", got)
	}
	_ = c.Close()

	for _, tc := range []struct {
		host  string
		p     Policy
		class string
	}{
		{"metadata.test", Policy{AllowLoopback: true}, ""}, // link-local or metadata, whichever is dialled first
		{"rebound.test", Policy{}, "loopback"},
		{"mapped.test", Policy{}, "loopback"},
		{"mixed.test", Policy{}, ""},
	} {
		c, err := dial(tc.p, tc.host)
		if err == nil {
			_ = c.Close()
			t.Errorf("%s: connected", tc.host)
			continue
		}
		var re *RefusedError
		if !errors.As(err, &re) {
			t.Errorf("%s: err = %v, want a *RefusedError", tc.host, err)
			continue
		}
		if tc.class != "" && re.Class != tc.class {
			t.Errorf("%s: refused as %q (%v), want %q", tc.host, re.Class, err, tc.class)
		}
		if !strings.Contains(re.Error(), re.Addr.String()) || !strings.Contains(re.Error(), re.Class) {
			t.Errorf("error text %q", re.Error())
		}
	}
}

// TestControlAddresses: the dial-time check sees the literal address the
// dialer is about to use: IPv4-mapped IPv6 and zoned addresses are
// judged by the address they denote; anything that is not ip:port is an
// error.
func TestControlAddresses(t *testing.T) {
	t.Parallel()
	p := Policy{}
	tests := []struct {
		addr string
		ok   bool
	}{
		{"8.8.8.8:443", true},
		{"[2001:4860::8888]:443", true},
		{"[::ffff:8.8.8.8]:443", true},
		{"[::ffff:169.254.169.254]:80", false},
		{"[::ffff:127.0.0.1]:80", false},
		{"[fe80::1%eth0]:80", false},
		{"[::ffff:100.100.100.200]:80", false},
		{"localhost:80", false},
		{"8.8.8.8", false},
		{"", false},
	}
	for _, tt := range tests {
		err := p.Control("tcp", tt.addr, nil)
		if (err == nil) != tt.ok {
			t.Errorf("Control(%q) = %v, want ok %v", tt.addr, err, tt.ok)
		}
	}
}
