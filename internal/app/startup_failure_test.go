package app

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
)

// openFDs counts this process's open file descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	return len(ents)
}

// settles polls until the goroutine and descriptor counts are back at (or below) the
// baseline; it reports what is still above after a generous wait.
func settles(t *testing.T, goroutines, fds int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		g, f := runtime.NumGoroutine(), openFDs(t)
		if g <= goroutines && f <= fds {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("leak: %d goroutines (baseline %d), %d fds (baseline %d)\n%s", g, goroutines, f, fds, buf[:n])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func freePorts(t *testing.T) (udp, tcp, control, ops int) {
	t.Helper()
	pick := func(network string) int {
		if network == "udp" {
			c, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			return c.LocalAddr().(*net.UDPAddr).Port
		}
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		return l.Addr().(*net.TCPAddr).Port
	}
	return pick("udp"), pick("tcp"), pick("tcp"), pick("tcp")
}

// TestNewFailureAtEveryStageReleasesEverything makes New fail at each of its stages and
// checks that it leaves nothing behind: no goroutine, no file descriptor, and every port
// it had bound is free again (a second New on the same ports succeeds).
func TestNewFailureAtEveryStageReleasesEverything(t *testing.T) {
	type stage struct {
		name string
		// break changes the config so New fails at this stage; it returns an undo for
		// whatever it holds (an occupied port).
		breakIt func(t *testing.T, c *config.Config) func()
	}
	occupy := func(network string, port func(*config.Config) int) func(t *testing.T, c *config.Config) func() {
		return func(t *testing.T, c *config.Config) func() {
			addr := netip.AddrPortFrom(lo, uint16(port(c))).String()
			if network == "udp" {
				pc, err := net.ListenPacket("udp4", addr)
				if err != nil {
					t.Fatal(err)
				}
				return func() { _ = pc.Close() }
			}
			l, err := net.Listen("tcp4", addr)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = l.Close() }
		}
	}
	stages := []stage{
		{"sip_udp_port_in_use", occupy("udp", func(c *config.Config) int { return c.SIPPortUDP })},
		{"sip_tcp_port_in_use", occupy("tcp", func(c *config.Config) int { return c.SIPPortTCP })},
		{"rtp_range_invalid", func(_ *testing.T, c *config.Config) func() {
			c.RTPPorts = config.PortRange{Min: 47000, Max: 46000}
			return func() {}
		}},
		{"limits_invalid", func(_ *testing.T, c *config.Config) func() {
			cs := maps.Clone(c.Consumers) // the good config shares the map
			a := cs["agency"]
			a.MaxChannels = c.GlobalChannels + 1
			cs["agency"] = a
			c.Consumers = cs
			return func() {}
		}},
		{"clips_broken", func(t *testing.T, c *config.Config) func() {
			c.ClipsDir = t.TempDir()
			if err := os.WriteFile(filepath.Join(c.ClipsDir, "broken.wav"), []byte("not a wav"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() {}
		}},
		{"spool_unusable", func(t *testing.T, c *config.Config) func() {
			f := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			c.SpoolDir = f
			return func() {}
		}},
		{"control_port_in_use", occupy("tcp", func(c *config.Config) int { return int(c.ControlAddr.Port()) })},
		{"ops_port_in_use", occupy("tcp", func(c *config.Config) int { return int(c.OpsAddr.Port()) })},
	}
	for _, st := range stages {
		t.Run(st.name, func(t *testing.T) {
			udp, tcp, ctl, ops := freePorts(t)
			cfg := testConfig(t)
			cfg.SIPPortUDP, cfg.SIPPortTCP = udp, tcp
			cfg.ControlAddr, cfg.OpsAddr = netip.AddrPortFrom(lo, uint16(ctl)), netip.AddrPortFrom(lo, uint16(ops))
			good := cfg
			// Warm up what the first New starts once per process (validators, runtime
			// metric readers), so the baseline is steady.
			if a, err := New(good, testOptions()); err == nil {
				_ = a.Stop(context.Background())
			} else {
				t.Fatalf("good config: %v", err)
			}
			undo := st.breakIt(t, &cfg)
			g0, f0 := runtime.NumGoroutine(), openFDs(t)
			if a, err := New(cfg, testOptions()); err == nil {
				_ = a.Stop(context.Background())
				undo()
				t.Fatal("New succeeded")
			} else {
				t.Logf("New: %v", err)
			}
			settles(t, g0, f0)
			undo()
			// Everything New had bound is free: the same ports work again.
			a, err := New(good, testOptions())
			if err != nil {
				t.Fatalf("New after a failed New on the same ports: %v", err)
			}
			if err := a.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := a.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStartStopReleasesEverything: a full Start and Stop leaves no goroutine or descriptor
// behind and frees every port.
func TestStartStopReleasesEverything(t *testing.T) {
	udp, tcp, ctl, ops := freePorts(t)
	cfg := testConfig(t)
	cfg.SIPPortUDP, cfg.SIPPortTCP = udp, tcp
	cfg.ControlAddr, cfg.OpsAddr = netip.AddrPortFrom(lo, uint16(ctl)), netip.AddrPortFrom(lo, uint16(ops))
	run := func() {
		a, err := New(cfg, testOptions())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := a.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run() // warm-up
	g0, f0 := runtime.NumGoroutine(), openFDs(t)
	for range 3 {
		run()
	}
	settles(t, g0, f0)
}
