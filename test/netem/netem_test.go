package netem

import (
	"bytes"
	"context"
	"errors"
	"math/bits"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func pkt(i int) []byte { return []byte{byte(i >> 8), byte(i), 0xAA, 0x55, 1, 2, 3, 4} }

// run feeds n packets 20 ms apart and returns every delivery.
func run(l *Link, n int) [][]Delivery {
	out := make([][]Delivery, n)
	for i := range n {
		out[i] = l.Process(pkt(i), t0.Add(time.Duration(i)*20*time.Millisecond))
	}
	return out
}

func TestZeroImpairmentPassesThrough(t *testing.T) {
	for _, l := range []*Link{nil, NewLink(1, Impairment{})} {
		for i := range 100 {
			in := pkt(i)
			ds := l.Process(in, t0)
			if len(ds) != 1 || !bytes.Equal(ds[0].Data, in) || ds[0].Delay != 0 {
				t.Fatalf("packet %d: %+v", i, ds)
			}
			ds[0].Data[0] ^= 0xFF
			if in[0] == ds[0].Data[0] {
				t.Fatal("delivery aliases the input")
			}
		}
	}
}

func TestSameSeedSameDecisions(t *testing.T) {
	imp := Impairment{Loss: 0.2, BurstStart: 0.02, Duplicate: 0.1, Reorder: 0.1, Jitter: 30 * time.Millisecond,
		Corrupt: 0.1, Truncate: 0.05}
	a, b := run(NewLink(42, imp), 2000), run(NewLink(42, imp), 2000)
	for i := range a {
		if len(a[i]) != len(b[i]) {
			t.Fatalf("packet %d: %d vs %d deliveries", i, len(a[i]), len(b[i]))
		}
		for j := range a[i] {
			if !bytes.Equal(a[i][j].Data, b[i][j].Data) || a[i][j].Delay != b[i][j].Delay {
				t.Fatalf("packet %d copy %d differs", i, j)
			}
		}
	}
	c := run(NewLink(43, imp), 2000)
	same := true
	for i := range a {
		if len(a[i]) != len(c[i]) {
			same = false
			break
		}
	}
	if same {
		t.Fatal("a different seed made the same drop decisions for 2000 packets")
	}
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if got < want-tol || got > want+tol {
		t.Fatalf("%s = %.4f, want %.3f ± %.3f", what, got, want, tol)
	}
}

func TestLossDuplicateReorderRates(t *testing.T) {
	const n = 20000
	l := NewLink(7, Impairment{Loss: 0.15, Duplicate: 0.1, Reorder: 0.05, ReorderDelay: 60 * time.Millisecond})
	ds := run(l, n)
	st := l.Stats()
	near(t, "loss", float64(st.Lost)/n, 0.15, 0.01)
	near(t, "dup", float64(st.Duplicated)/float64(n-int(st.Lost)), 0.10, 0.01)
	near(t, "reorder", float64(st.Reordered)/float64(st.Delivered), 0.05, 0.01)
	var delivered, held uint64
	for _, d := range ds {
		delivered += uint64(len(d))
		for _, x := range d {
			if x.Delay == 60*time.Millisecond {
				held++
			} else if x.Delay != 0 {
				t.Fatalf("unexpected delay %v", x.Delay)
			}
		}
	}
	if delivered != st.Delivered || held != st.Reordered {
		t.Fatalf("stats %+v disagree with deliveries %d / held %d", st, delivered, held)
	}
	if st.In != n || st.In+st.Duplicated != st.Delivered+st.Lost {
		t.Fatalf("stats do not add up: %+v", st)
	}
}

func TestBurstLossDropsConsecutivePackets(t *testing.T) {
	l := NewLink(3, Impairment{BurstStart: 0.01, BurstLen: 7})
	ds := run(l, 20000)
	var runs []int
	cur := 0
	for _, d := range ds {
		if len(d) == 0 {
			cur++
			continue
		}
		if cur > 0 {
			runs = append(runs, cur)
		}
		cur = 0
	}
	if len(runs) < 50 {
		t.Fatalf("only %d bursts", len(runs))
	}
	for _, r := range runs {
		if r%7 != 0 { // back-to-back bursts merge into multiples of 7
			t.Fatalf("burst of %d packets, want a multiple of 7 (runs %v)", r, runs)
		}
	}
	if st := l.Stats(); st.BurstLost == 0 || st.Lost != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestDelayAndJitterBounds(t *testing.T) {
	l := NewLink(9, Impairment{Delay: 10 * time.Millisecond, Jitter: 80 * time.Millisecond})
	var lo, hi time.Duration = time.Hour, 0
	for _, d := range run(l, 5000) {
		lo, hi = min(lo, d[0].Delay), max(hi, d[0].Delay)
	}
	if lo < 10*time.Millisecond || hi > 90*time.Millisecond || hi-lo < 70*time.Millisecond {
		t.Fatalf("delays in [%v, %v], want spread over [10ms, 90ms]", lo, hi)
	}
}

func TestCorruptionFlipsExactlyNBits(t *testing.T) {
	l := NewLink(11, Impairment{Corrupt: 1, CorruptBits: 3})
	for i := range 500 {
		in := pkt(i)
		out := l.Process(in, t0)[0].Data
		flipped := 0
		for j := range in {
			flipped += bits.OnesCount8(in[j] ^ out[j])
		}
		if flipped != 3 {
			t.Fatalf("packet %d: %d bits flipped", i, flipped)
		}
	}
}

func TestTruncationShortens(t *testing.T) {
	l := NewLink(5, Impairment{Truncate: 1})
	for i := range 500 {
		in := pkt(i)
		out := l.Process(in, t0)[0].Data
		if len(out) >= len(in) || !bytes.Equal(out, in[:len(out)]) {
			t.Fatalf("packet %d: %x from %x", i, out, in)
		}
	}
}

func TestBlackholeForAPeriod(t *testing.T) {
	l := NewLink(1, Impairment{})
	l.BlackholeUntil(t0.Add(10 * time.Second))
	if len(l.Process(pkt(0), t0)) != 0 || len(l.Process(pkt(1), t0.Add(9999*time.Millisecond))) != 0 {
		t.Fatal("packet crossed the blackhole")
	}
	if len(l.Process(pkt(2), t0.Add(10*time.Second))) != 1 {
		t.Fatal("blackhole did not end")
	}
	l.SetBlackhole(true)
	if len(l.Process(pkt(3), t0.Add(time.Hour))) != 0 {
		t.Fatal("SetBlackhole(true) let a packet through")
	}
	l.SetBlackhole(false)
	if len(l.Process(pkt(4), t0.Add(time.Hour))) != 1 {
		t.Fatal("SetBlackhole(false) kept dropping")
	}
	if st := l.Stats(); st.Blackholed != 3 {
		t.Fatalf("Blackholed = %d", st.Blackholed)
	}
}

func TestRatePolicer(t *testing.T) {
	l := NewLink(1, Impairment{RatePPS: 100, RateBurst: 10})
	// 1000 packets in one second (1 ms apart): about burst + 100 pass.
	pass := 0
	for i := range 1000 {
		pass += len(l.Process(pkt(i), t0.Add(time.Duration(i)*time.Millisecond)))
	}
	if pass < 105 || pass > 112 {
		t.Fatalf("%d packets passed a 100 pps policer in 1 s", pass)
	}
	// Well under the rate everything passes.
	l2 := NewLink(1, Impairment{RatePPS: 100})
	for i := range 1000 {
		if len(l2.Process(pkt(i), t0.Add(time.Duration(i)*20*time.Millisecond))) != 1 {
			t.Fatalf("packet %d dropped at 50 pps", i)
		}
	}
}

func TestMangleAndReplaceAll(t *testing.T) {
	l := NewLink(1, Impairment{Mangle: func(b []byte) []byte {
		if b[0] == 'x' {
			return nil
		}
		return ReplaceAll("127.0.0.1:5060", "127.0.0.9:7000")(b)
	}})
	if ds := l.Process([]byte("x"), t0); len(ds) != 0 {
		t.Fatal("Mangle nil did not drop")
	}
	ds := l.Process([]byte("Contact: <sip:a@127.0.0.1:5060>"), t0)
	if string(ds[0].Data) != "Contact: <sip:a@127.0.0.9:7000>" {
		t.Fatalf("got %q", ds[0].Data)
	}
	if st := l.Stats(); st.Mangled != 1 || st.Delivered != 1 {
		t.Fatalf("stats %+v", st)
	}
}

func TestSetKeepsCounters(t *testing.T) {
	l := NewLink(1, Impairment{Loss: 1})
	l.Process(pkt(0), t0)
	l.Set(Impairment{})
	if len(l.Process(pkt(1), t0)) != 1 || l.Stats().Lost != 1 || l.Impairment().Loss != 0 {
		t.Fatalf("stats %+v", l.Stats())
	}
}

func listen(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func recvN(t *testing.T, c net.PacketConn, n int, d time.Duration) [][]byte {
	t.Helper()
	var got [][]byte
	buf := make([]byte, 2048)
	_ = c.SetReadDeadline(time.Now().Add(d))
	for len(got) < n {
		k, _, err := c.ReadFrom(buf)
		if err != nil {
			break
		}
		got = append(got, slices.Clone(buf[:k]))
	}
	return got
}

func TestConnImpairsBothDirections(t *testing.T) {
	peer := listen(t)
	raw := listen(t)
	out := NewLink(1, Impairment{Loss: 1})
	in := NewLink(2, Impairment{Duplicate: 1, Delay: 30 * time.Millisecond})
	c := Wrap(raw, out, in)
	defer func() { _ = c.Close() }()

	// Writes are swallowed by the out link but reported as written.
	if n, err := c.WriteTo([]byte("hello"), peer.LocalAddr()); err != nil || n != 5 {
		t.Fatalf("WriteTo = %d, %v", n, err)
	}
	if got := recvN(t, peer, 1, 200*time.Millisecond); len(got) != 0 {
		t.Fatalf("peer received %q through a 100%% loss link", got)
	}
	// Reads are duplicated and delayed.
	start := time.Now()
	if _, err := peer.WriteTo([]byte("ping"), c.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	got := recvN(t, c, 2, 2*time.Second)
	if len(got) != 2 || string(got[0]) != "ping" || string(got[1]) != "ping" {
		t.Fatalf("got %q", got)
	}
	if time.Since(start) < 25*time.Millisecond {
		t.Fatal("read not delayed")
	}
	out.Set(Impairment{})
	if _, err := c.WriteTo([]byte("clean"), peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if got := recvN(t, peer, 1, 2*time.Second); len(got) != 1 || string(got[0]) != "clean" {
		t.Fatalf("peer got %q", got)
	}
}

func TestConnDeadlineAndClose(t *testing.T) {
	c := Wrap(listen(t), nil, nil)
	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, _, err := c.ReadFrom(make([]byte, 10)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	_ = c.SetReadDeadline(time.Time{})
	done := make(chan error, 1)
	go func() {
		_, _, err := c.ReadFrom(make([]byte, 10))
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = c.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadFrom not woken by Close")
	}
	if _, err := c.WriteTo([]byte("x"), c.LocalAddr()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("WriteTo after close: %v", err)
	}
}

// echoServer answers each datagram with "echo:" + payload and records the sources.
type echoServer struct {
	c       *net.UDPConn
	mu      sync.Mutex
	sources []string
}

func newEcho(t *testing.T) *echoServer {
	e := &echoServer{c: listen(t)}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := e.c.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			e.mu.Lock()
			if !slices.Contains(e.sources, from.String()) {
				e.sources = append(e.sources, from.String())
			}
			e.mu.Unlock()
			_, _ = e.c.WriteToUDPAddrPort(append([]byte("echo:"), buf[:n]...), from)
		}
	}()
	return e
}

func TestProxyRelaysWithStableSourceAndRewrite(t *testing.T) {
	srv := newEcho(t)
	lo := netip.MustParseAddr("127.0.0.1")
	p, err := NewProxy(ProxyOptions{
		Listen:          netip.AddrPortFrom(lo, 0),
		Upstream:        srv.c.LocalAddr().(*net.UDPAddr).AddrPort(),
		UpstreamRewrite: ReplaceAll("client", "CLIENT"),
		ClientRewrite:   ReplaceAll("echo:", "ECHO:"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	a, b := listen(t), listen(t)
	for i := range 5 {
		for _, c := range []*net.UDPConn{a, b} {
			if _, err := c.WriteToUDPAddrPort([]byte("client"), p.Addr()); err != nil {
				t.Fatal(err)
			}
			got := recvN(t, c, 1, 2*time.Second)
			if len(got) != 1 || string(got[0]) != "ECHO:CLIENT" {
				t.Fatalf("round %d: got %q", i, got)
			}
		}
	}
	srv.mu.Lock()
	sources := slices.Clone(srv.sources)
	srv.mu.Unlock()
	if len(sources) != 2 || p.Sessions() != 2 {
		t.Fatalf("server saw sources %v, proxy has %d sessions; want one stable source per client", sources, p.Sessions())
	}
	src, ok := p.UpstreamSource(a.LocalAddr().(*net.UDPAddr).AddrPort())
	if !ok || !slices.Contains(sources, src.String()) {
		t.Fatalf("UpstreamSource %v not among %v", src, sources)
	}
}

func TestProxyImpairsEachDirection(t *testing.T) {
	srv := newEcho(t)
	up := NewLink(1, Impairment{Loss: 0.5})
	p, err := NewProxy(ProxyOptions{
		Listen:     netip.MustParseAddrPort("127.0.0.1:0"),
		Upstream:   srv.c.LocalAddr().(*net.UDPAddr).AddrPort(),
		ToUpstream: up,
		ToClient:   NewLink(2, Impairment{Duplicate: 1}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	c := listen(t)
	const n = 200
	for i := range n {
		_, _ = c.WriteToUDPAddrPort([]byte{byte(i)}, p.Addr())
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	want := 2 * int(up.Stats().Delivered)
	var got [][]byte
	for ctx.Err() == nil && len(got) < want {
		got = append(got, recvN(t, c, want-len(got), 200*time.Millisecond)...)
	}
	if st := up.Stats(); st.In != n || st.Lost < 60 || st.Lost > 140 {
		t.Fatalf("upstream stats %+v", st)
	}
	if len(got) != want {
		t.Fatalf("client got %d replies, want %d (every surviving request echoed twice)", len(got), want)
	}
	for _, g := range got {
		if !strings.HasPrefix(string(g), "echo:") {
			t.Fatalf("reply %q", g)
		}
	}
}
