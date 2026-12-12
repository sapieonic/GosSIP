//go:build otelbench

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/telemetry/otlptest"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// otelBenchKnobs is the benchmark profile, from the environment.
type otelBenchKnobs struct {
	concurrent int           // GOSSIP_OTELBENCH_CALLS (default 200): steady-state live calls
	hold       time.Duration // GOSSIP_OTELBENCH_HOLD (default 20s): each call's talk time
	warmup     time.Duration // GOSSIP_OTELBENCH_WARMUP (default 60s): steady state, OTLP queues full when down
	window     time.Duration // GOSSIP_OTELBENCH_DURATION (default 60s): the measured window
	rounds     int           // GOSSIP_OTELBENCH_ROUNDS (default 1): every mode once per round
	modes      []string      // GOSSIP_OTELBENCH_MODES (default off,on,blackhole,refused)
	reportOnly bool          // GOSSIP_OTELBENCH_REPORT_ONLY: log the budgets, do not fail on them
}

func loadOTelBenchKnobs(t *testing.T) otelBenchKnobs {
	t.Helper()
	k := otelBenchKnobs{concurrent: 200, hold: 20 * time.Second, warmup: 60 * time.Second, window: 60 * time.Second,
		rounds: 1, modes: []string{"off", "on", "blackhole", "refused"}}
	dur := func(name string, v *time.Duration) {
		if s := os.Getenv(name); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				t.Fatalf("%s=%q: want a positive duration", name, s)
			}
			*v = d
		}
	}
	num := func(name string, v *int) {
		if s := os.Getenv(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				t.Fatalf("%s=%q: want a positive integer", name, s)
			}
			*v = n
		}
	}
	dur("GOSSIP_OTELBENCH_HOLD", &k.hold)
	dur("GOSSIP_OTELBENCH_WARMUP", &k.warmup)
	dur("GOSSIP_OTELBENCH_DURATION", &k.window)
	num("GOSSIP_OTELBENCH_CALLS", &k.concurrent)
	num("GOSSIP_OTELBENCH_ROUNDS", &k.rounds)
	k.reportOnly = os.Getenv("GOSSIP_OTELBENCH_REPORT_ONLY") != ""
	if s := os.Getenv("GOSSIP_OTELBENCH_MODES"); s != "" {
		k.modes = strings.Split(s, ",")
	}
	return k
}

// otelBenchResult is one mode's measurement over the window.
type otelBenchResult struct {
	mode        string
	callSeconds float64       // ∫ live calls dt
	cpu         time.Duration // edge process CPU (user + system)
	calls       int64         // calls started in the window
	allocs      uint64        // heap allocations (objects) in the window
	allocBytes  uint64
	heapStart   uint64 // heap after GC at the window's start and end, and the largest sample
	heapEnd     uint64
	heapMax     uint64
	queued      int    // OTLP items waiting at the end
	dropped     uint64 // OTLP items lost in the window
	failed      int64  // calls that did not complete
	avgLive     float64
}

func (r otelBenchResult) cpuPerCallSecond() float64 {
	return float64(r.cpu.Microseconds()) / r.callSeconds
}

func getStats(url string) (childStats, error) {
	res, err := http.Get(url) //nolint:noctx // loopback benchmark endpoint
	if err != nil {
		return childStats{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var st childStats
	return st, json.NewDecoder(res.Body).Decode(&st)
}

// runOTelBenchMode runs the edge (a child process, measured alone) in one telemetry
// mode under k.concurrent live outbound calls with media both ways (the trunk's RTP
// echoed back by the consumer), and measures the window after the warm-up.
func runOTelBenchMode(t *testing.T, k otelBenchKnobs, mode string, ip int) otelBenchResult {
	t.Helper()
	spec, agency := newChildSpec(t)
	spec.Stats, spec.JSONLogs = true, true
	spec.Channels = k.concurrent * 3 / 2
	// A range of its own, wider than a test slot: two ports per call.
	spec.RTPMin, spec.RTPMax = 24000, 24000+4*k.concurrent+399
	switch mode {
	case "off":
	case "on":
		spec.OTelEndpoint = otlptest.NewReceiver(t).URL()
	case "blackhole":
		r := otlptest.NewReceiver(t)
		r.SetBlackhole(true)
		spec.OTelEndpoint = r.URL()
	case "refused":
		spec.OTelEndpoint = closedEndpoint(t)
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	ch := startChild(t, spec)
	ctl := agency.Control(ch.ready.Control)
	agency.SetStreamBehaviour("", fakeconsumer.StreamBehaviour{Echo: true, DiscardMedia: true})
	tr := newTrunk(t, simtrunk.Options{IP: fmt.Sprintf("127.0.0.%d", ip), DisableTCP: true})
	ts := trunkSpec(tr, "udp")
	ts.MaxChannels = spec.Channels
	if res, err := ctl.PutTrunk(context.Background(), "bench", ts); err != nil || res.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT trunk: %v", err)
	}
	noCapture := simtrunk.Media{Capture: -1}

	var (
		started, failed atomic.Int64
		wg              sync.WaitGroup
		stop            = make(chan struct{})
	)
	interval := k.hold / time.Duration(k.concurrent)
	loadDone := make(chan struct{})
	go func() {
		defer close(loadDone)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			n := fmt.Sprintf("+91977%07d", i)
			s := answered(20*time.Millisecond, k.hold)
			s.Media = noCapture
			tr.SetScript(n, s)
			started.Add(1)
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), k.hold+30*time.Second)
				defer cancel()
				res, err := ctl.Dial(ctx, dialReq(agency, "bench", n, n), "")
				if err != nil || res.JSON201 == nil {
					failed.Add(1)
					return
				}
				ev, err := agency.WaitHangup(ctx, res.JSON201.Id)
				if err != nil || ev.Status() != "completed" {
					failed.Add(1)
				}
			})
		}
	}()

	time.Sleep(k.warmup)
	first, err := getStats(ch.ready.Stats)
	if err != nil {
		t.Fatal(err)
	}
	calls0, failed0 := started.Load(), failed.Load()
	res := otelBenchResult{mode: mode, heapStart: first.HeapAlloc}
	last := time.Now()
	end := last.Add(k.window)
	res.heapMax = first.HeapAlloc
	for i := 1; time.Now().Before(end); i++ {
		time.Sleep(time.Second)
		url := ch.ready.Stats + "?quick"
		if i%15 == 0 { // a heap sample (with a GC) every 15 s, the same in every mode
			url = ch.ready.Stats
		}
		q, err := getStats(url)
		if err != nil {
			t.Fatal(err)
		}
		res.heapMax = max(res.heapMax, q.HeapAlloc)
		now := time.Now()
		res.callSeconds += float64(q.Active) * now.Sub(last).Seconds()
		last = now
	}
	final, err := getStats(ch.ready.Stats)
	if err != nil {
		t.Fatal(err)
	}
	res.cpu = final.CPU - first.CPU
	res.calls = started.Load() - calls0
	res.allocs, res.allocBytes = final.Allocs-first.Allocs, final.AllocBytes-first.AllocBytes
	res.heapEnd = final.HeapAlloc
	res.heapMax = max(res.heapMax, final.HeapAlloc)
	res.queued, res.dropped = final.OTelQueued, final.OTelDropped-first.OTelDropped
	res.avgLive = res.callSeconds / k.window.Seconds()
	close(stop)
	<-loadDone
	wg.Wait()
	res.failed = failed.Load() - failed0
	if f := failed.Load(); f > 0 {
		t.Errorf("%s: %d of %d calls did not complete", mode, f, started.Load())
	}
	return res
}

// TestOTelBench is the overhead benchmark of ADR 0032 §8 (make otel-bench): the same
// load of k.concurrent live outbound calls with media, with telemetry off, on to a local
// OTLP receiver, and on to a collector that black-holes requests or refuses connections.
// It reports the edge's CPU per call-second (getrusage), allocations per call and heap
// after GC, and requires CPU within 5 % of "off" and heap growth under 10 MB in every
// mode. Run alone: other processes on the machine skew the CPU figures.
func TestOTelBench(t *testing.T) {
	k := loadOTelBenchKnobs(t)
	results := map[string][]otelBenchResult{}
	ip := 80
	for round := range k.rounds {
		for _, mode := range k.modes {
			ip++
			var r otelBenchResult
			t.Run(fmt.Sprintf("%s_%d", mode, round+1), func(t *testing.T) { r = runOTelBenchMode(t, k, mode, ip) })
			t.Logf("%-9s live %.0f, calls %d, CPU %s, %.1f µs CPU per call-second, %.0f allocs/call, %.1f KB/call, heap %.1f → %.1f MB (max %.1f), OTLP queued %d, dropped %d",
				mode, r.avgLive, r.calls, r.cpu.Round(time.Millisecond), r.cpuPerCallSecond(),
				float64(r.allocs)/float64(r.calls), float64(r.allocBytes)/float64(r.calls)/1024,
				float64(r.heapStart)/(1<<20), float64(r.heapEnd)/(1<<20), float64(r.heapMax)/(1<<20), r.queued, r.dropped)
			results[mode] = append(results[mode], r)
		}
	}

	mean := func(rs []otelBenchResult, f func(otelBenchResult) float64) float64 {
		var s float64
		for _, r := range rs {
			s += f(r)
		}
		return s / float64(len(rs))
	}
	cpu := func(r otelBenchResult) float64 { return r.cpuPerCallSecond() }
	var b strings.Builder
	fmt.Fprintf(&b, "| Mode | Live calls | CPU per call-second | vs off | Allocs per call | KB allocated per call | Heap after GC, start → end (max) | OTLP dropped in window |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|\n")
	off := results["off"]
	for _, mode := range k.modes {
		rs := results[mode]
		if len(rs) == 0 {
			continue
		}
		rel := "—"
		if len(off) > 0 && mode != "off" {
			rel = fmt.Sprintf("%+.1f %%", (mean(rs, cpu)/mean(off, cpu)-1)*100)
		}
		fmt.Fprintf(&b, "| %s | %.0f | %.1f µs | %s | %.0f | %.1f | %.1f → %.1f MB (%.1f) | %.0f |\n", mode,
			mean(rs, func(r otelBenchResult) float64 { return r.avgLive }), mean(rs, cpu), rel,
			mean(rs, func(r otelBenchResult) float64 { return float64(r.allocs) / float64(r.calls) }),
			mean(rs, func(r otelBenchResult) float64 { return float64(r.allocBytes) / float64(r.calls) / 1024 }),
			mean(rs, func(r otelBenchResult) float64 { return float64(r.heapStart) / (1 << 20) }),
			mean(rs, func(r otelBenchResult) float64 { return float64(r.heapEnd) / (1 << 20) }),
			mean(rs, func(r otelBenchResult) float64 { return float64(r.heapMax) / (1 << 20) }),
			mean(rs, func(r otelBenchResult) float64 { return float64(r.dropped) }))
	}
	t.Logf("results (%d round(s), %v window, %d target live calls):\n%s", k.rounds, k.window, k.concurrent, b.String())
	if out := os.Getenv("GOSSIP_OTELBENCH_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(b.String()), 0o600); err != nil {
			t.Error(err)
		}
	}

	over := t.Errorf
	if k.reportOnly {
		over = t.Logf
	}
	for mode, rs := range results {
		if mode != "off" && len(off) > 0 {
			if ratio := mean(rs, cpu) / mean(off, cpu); ratio > 1.05 {
				over("%s: CPU per call-second %.1f %% above off (budget 5 %%)", mode, (ratio-1)*100)
			}
		}
		for _, r := range rs {
			if growth := int64(r.heapEnd) - int64(r.heapStart); growth > 10<<20 {
				over("%s: heap grew by %.1f MB over the window (budget 10 MB)", mode, float64(growth)/(1<<20))
			}
		}
	}
}
