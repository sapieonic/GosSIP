//go:build load

package load

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/app"
	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/recording"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

var loopback = netip.MustParseAddr("127.0.0.1")

const (
	consumerID = "agency"
	adminTok   = "gat_load_admin_token_0123456789abcdefghijklmnop"
	fromNum    = "+918045671234"
	// channels is the edge, consumer and trunk channel limit: well above the concurrency
	// the default load reaches (CPS × (hold + setup)).
	channels = 400
)

func TestMain(m *testing.M) {
	sip.SetLibraryLogger(testLogger())
	os.Exit(m.Run())
}

func testLogger() *slog.Logger {
	if os.Getenv("GOSSIP_LOAD_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

// knobs is the load profile, from the environment.
type knobs struct {
	calls, inboundCalls int
	cps                 float64
	hold                time.Duration
}

func loadKnobs(t testing.TB) knobs {
	t.Helper()
	k := knobs{calls: 200, inboundCalls: 100, cps: 20, hold: 2 * time.Second}
	envInt := func(name string, v *int) {
		if s := os.Getenv(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				t.Fatalf("%s=%q: want a positive integer", name, s)
			}
			*v = n
		}
	}
	envInt("GOSSIP_LOAD_CALLS", &k.calls)
	envInt("GOSSIP_LOAD_INBOUND_CALLS", &k.inboundCalls)
	if s := os.Getenv("GOSSIP_LOAD_CPS"); s != "" {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f <= 0 {
			t.Fatalf("GOSSIP_LOAD_CPS=%q: want a positive number", s)
		}
		k.cps = f
	}
	if s := os.Getenv("GOSSIP_LOAD_HOLD"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			t.Fatalf("GOSSIP_LOAD_HOLD=%q: want a duration", s)
		}
		k.hold = d
	}
	return k
}

// requireSIPp skips the test when sipp is not installed and returns its path.
func requireSIPp(t testing.TB) string {
	t.Helper()
	p, err := exec.LookPath("sipp")
	if err != nil {
		t.Skip("sipp not on PATH (apt-get install sip-tester)")
	}
	return p
}

// edge is one in-process GosSIP with its fake consumer.
type edge struct {
	app      *app.App
	cfg      config.Config
	consumer *fakeconsumer.Consumer
	ctl      *fakeconsumer.Control
}

// rtpRange is the edge's RTP range: below the kernel's ephemeral range (32768+) and away
// from the ranges test/e2e uses (20000–31999), so a load run can share a host with it.
// SIPp's own ports come from sippPorts.
var rtpRange = config.PortRange{Min: 16000, Max: 17999}

// sippPorts is where SIPp's signalling and media ports are picked from.
var sippPorts = [2]int{15000, 15999}

// newEdge starts an edge on loopback with generous limits and one consumer whose media
// endpoint echoes every audio frame back.
func newEdge(t *testing.T) *edge {
	t.Helper()
	fc := fakeconsumer.New(t, fakeconsumer.Options{
		ConsumerID: consumerID,
		Token:      "gtk_load_" + consumerID + "_token_0123456789abcdefghijklmnop",
		Secrets:    []string{"gsk_load_" + consumerID + "_secret_0123456789abcdefghijklmnop"},
	})
	fc.SetStreamBehaviour("", fakeconsumer.StreamBehaviour{Echo: true})
	cfg := config.Config{
		ExternalIP: loopback, BindIP: loopback,
		RTPPorts:     rtpRange,
		ControlAddr:  netip.AddrPortFrom(loopback, 0),
		OpsAddr:      netip.AddrPortFrom(loopback, 0),
		HTTPMaxConns: 1024, HTTPMaxConnsPerIP: 256, // the configuration defaults
		AdminToken:           adminTok,
		GlobalChannels:       channels,
		DialResponseTimeout:  10 * time.Second,
		OfferBudget:          4 * time.Second,
		DrainDeadline:        10 * time.Second,
		NoRTPTimeout:         10 * time.Second,
		SpoolDir:             t.TempDir(),
		RecordingPresignTTL:  5 * time.Minute,
		RecordingMaxSpoolAge: time.Hour,
		AllowInsecureURLs:    true,
		Consumers: map[core.ConsumerID]config.Consumer{
			consumerID: {
				ID: consumerID, Tokens: []core.Secret{core.Secret(fc.Token())},
				CallbackSecrets: []core.Secret{core.Secret(fc.Secrets()[0])},
				CallbackURL:     fc.CallbackURL(), InboundOfferURL: fc.OfferURL(),
				AllowedURLPrefixes: fc.URLPrefix(),
				ReservedChannels:   1, MaxChannels: channels, CPS: 500,
				RecordingBucket: consumerID + "-recordings", RecordingPrefix: "gossip/", RecordingRegion: "ap-south-1",
			},
		},
	}
	a, err := app.New(cfg, app.Options{
		Logger:               testLogger(),
		Version:              "load",
		ObjectStore:          recording.NewMemStore(),
		CallbackRetry:        callbacks.RetryPolicy{Initial: 50 * time.Millisecond, Max: 500 * time.Millisecond, MaxElapsed: 30 * time.Second},
		UploadInitialBackoff: 100 * time.Millisecond,
		UploadMaxBackoff:     300 * time.Millisecond,
		RegisterStartSpread:  -1,
		AllowLoopbackMedia:   true,
		AllowLoopbackEgress:  true,
		// SIPp and the edge share 127.0.0.1; the source rate limit must not shed the load.
		SourceLimits: netguard.Limits{Rate: 1e6, Burst: 1e6},
		TrunkGuard:   trunks.PublicGuard{}.AllowLoopbackForTests(),
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := a.Stop(ctx); err != nil {
			t.Logf("app.Stop: %v", err)
		}
	})
	return &edge{app: a, cfg: cfg, consumer: fc, ctl: fc.Control(a.ControlURL())}
}

// metrics fetches the Prometheus text from the ops endpoint.
func (e *edge) metrics(t testing.TB) string {
	t.Helper()
	res, err := http.Get(e.app.OpsURL() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// metricSum sums every series of name whose labels contain all label fragments; ok is false
// when no series matched.
func metricSum(text, name string, labels ...string) (sum float64, ok bool) {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		match := true
		for _, l := range labels {
			if !strings.Contains(line, l) {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		var v float64
		if _, err := fmt.Sscan(line[strings.LastIndexByte(line, ' ')+1:], &v); err == nil {
			sum += v
			ok = true
		}
	}
	return sum, ok
}

// waitIdle waits until the edge has no call in progress, by its session table and by the
// sip_calls_active gauge.
func (e *edge) waitIdle(t testing.TB, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := e.app.Calls().WaitIdle(ctx); err != nil {
		t.Fatalf("calls still active after %v: %d", d, e.app.Calls().Active())
	}
	deadline := time.Now().Add(d)
	for {
		v, _ := metricSum(e.metrics(t), "sip_calls_active")
		if v == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sip_calls_active = %v after the run", v)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// checkRTPPortsFree requires every port of the edge's RTP range to be bindable again (no
// RTP or RTCP socket left open), retrying for a while as sockets close asynchronously.
func checkRTPPortsFree(t testing.TB, r config.PortRange) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		busy := busyPorts(r)
		if len(busy) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d RTP ports still bound after the run, e.g. %v", len(busy), busy[:min(10, len(busy))])
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func busyPorts(r config.PortRange) []int {
	var busy []int
	for p := r.Min; p <= r.Max; p++ {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p})
		if err != nil {
			busy = append(busy, p)
			continue
		}
		_ = c.Close()
	}
	return busy
}

// checkGoroutines waits until the goroutine count is back within slack of base.
func checkGoroutines(t testing.TB, base, slack int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+slack {
			t.Logf("goroutines: %d (baseline %d)", n, base)
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			t.Errorf("goroutine leak: %d running, baseline %d (+%d allowed)\n%s", n, base, slack, buf)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// freeUDPPorts finds n consecutive free UDP ports on loopback starting at an even port
// in [lo, hi) (SIPp's -rtp_echo also binds media_port+2).
func freeUDPPorts(t testing.TB, lo, hi, n int) int {
	t.Helper()
	for p := lo; p+n <= hi; p += 2 {
		ok := true
		for i := range n {
			c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p + i})
			if err != nil {
				ok = false
				break
			}
			_ = c.Close()
		}
		if ok {
			return p
		}
	}
	t.Fatalf("no %d free UDP ports in [%d, %d)", n, lo, hi)
	return 0
}

// sippRun is one SIPp process.
type sippRun struct {
	cmd  *exec.Cmd
	dir  string
	out  *bytes.Buffer
	done chan struct{} // closed once the process exited; err is then set
	err  error
}

// startSIPp copies scenario from testdata into a temporary directory and runs sipp there
// with args (plus -sf, -nostdin and error tracing). It is killed at cleanup if still running.
func startSIPp(t testing.TB, bin, scenario string, args ...string) *sippRun {
	t.Helper()
	dir := t.TempDir()
	src, err := os.ReadFile(filepath.Join("testdata", scenario))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, scenario), src, 0o600); err != nil {
		t.Fatal(err)
	}
	all := append([]string{"-sf", scenario, "-nostdin", "-trace_err", "-trace_stat", "-fd", "1", "-trace_screen"}, args...)
	cmd := exec.Command(bin, all...)
	cmd.Dir = dir
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sipp: %v", err)
	}
	r := &sippRun{cmd: cmd, dir: dir, out: out, done: make(chan struct{})}
	go func() {
		r.err = cmd.Wait()
		close(r.done)
	}()
	t.Cleanup(func() {
		select {
		case <-r.done:
		default:
			_ = cmd.Process.Kill()
			<-r.done
		}
	})
	t.Logf("sipp %s", strings.Join(all, " "))
	return r
}

// wait waits for SIPp to exit and returns its exit code (-1 on timeout, after killing it).
func (r *sippRun) wait(d time.Duration) (int, error) {
	select {
	case <-r.done:
		if r.err == nil {
			return 0, nil
		}
		if ee := (*exec.ExitError)(nil); errors.As(r.err, &ee) {
			return ee.ExitCode(), nil
		}
		return -1, r.err
	case <-time.After(d):
		_ = r.cmd.Process.Kill()
		<-r.done
		return -1, fmt.Errorf("sipp still running after %v", d)
	}
}

// report returns SIPp's final screen and error log (for test logs).
func (r *sippRun) report() string {
	var b strings.Builder
	files, _ := filepath.Glob(filepath.Join(r.dir, "*_screen.log"))
	errs, _ := filepath.Glob(filepath.Join(r.dir, "*_errors.log"))
	for _, f := range append(files, errs...) {
		data, _ := os.ReadFile(f)
		if len(data) > 8000 {
			data = append(data[:8000:8000], "\n…(truncated)"...)
		}
		fmt.Fprintf(&b, "--- %s\n%s\n", filepath.Base(f), data)
	}
	if b.Len() == 0 {
		out := r.out.String()
		if len(out) > 8000 {
			out = out[len(out)-8000:]
		}
		b.WriteString(out)
	}
	return b.String()
}

// errorLog returns the contents of SIPp's unexpected-message log ("" when none).
func (r *sippRun) errorLog() string {
	errs, _ := filepath.Glob(filepath.Join(r.dir, "*_errors.log"))
	var b strings.Builder
	for _, f := range errs {
		data, _ := os.ReadFile(f)
		b.Write(data)
	}
	return b.String()
}

// pctl returns the p-th percentile (0–100) of ds by nearest rank.
func pctl(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	i := int(float64(len(s))*p/100+0.999999) - 1
	return s[max(0, min(i, len(s)-1))]
}

func summary(ds []time.Duration) string {
	return fmt.Sprintf("n=%d p50=%v p95=%v p99=%v max=%v", len(ds),
		pctl(ds, 50).Round(100*time.Microsecond), pctl(ds, 95).Round(100*time.Microsecond),
		pctl(ds, 99).Round(100*time.Microsecond), pctl(ds, 100).Round(100*time.Microsecond))
}

func ptr[T any](v T) *T { return &v }
