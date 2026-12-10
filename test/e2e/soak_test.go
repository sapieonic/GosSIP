//go:build soak

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// soakKnobs is the soak profile, from the environment.
type soakKnobs struct {
	duration time.Duration // GOSSIP_SOAK_DURATION (default 2m; the nightly job uses 10m)
	cps      float64       // GOSSIP_SOAK_CPS (default 10)
	minHold  time.Duration // GOSSIP_SOAK_HOLD_MIN (default 3s)
	maxHold  time.Duration // GOSSIP_SOAK_HOLD_MAX (default 6s)
	sample   time.Duration // GOSSIP_SOAK_SAMPLE (default 10s)
}

func loadSoakKnobs(t *testing.T) soakKnobs {
	t.Helper()
	k := soakKnobs{duration: 2 * time.Minute, cps: 10, minHold: 3 * time.Second, maxHold: 6 * time.Second, sample: 10 * time.Second}
	dur := func(name string, v *time.Duration) {
		if s := os.Getenv(name); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				t.Fatalf("%s=%q: want a positive duration", name, s)
			}
			*v = d
		}
	}
	dur("GOSSIP_SOAK_DURATION", &k.duration)
	dur("GOSSIP_SOAK_HOLD_MIN", &k.minHold)
	dur("GOSSIP_SOAK_HOLD_MAX", &k.maxHold)
	dur("GOSSIP_SOAK_SAMPLE", &k.sample)
	if s := os.Getenv("GOSSIP_SOAK_CPS"); s != "" {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f <= 0 {
			t.Fatalf("GOSSIP_SOAK_CPS=%q: want a positive number", s)
		}
		k.cps = f
	}
	return k
}

type soakSample struct {
	at time.Time
	childStats
	calls int64 // calls started so far
}

func fetchStats(t *testing.T, url string) childStats {
	t.Helper()
	res, err := http.Get(url) //nolint:noctx // test helper against a loopback endpoint
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	var st childStats
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		t.Fatalf("stats: %v", err)
	}
	return st
}

// slope is the least-squares slope of ys against xs.
func slope(xs, ys []float64) float64 {
	n := float64(len(xs))
	var sx, sy, sxx, sxy float64
	for i := range xs {
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
	}
	d := n*sxx - sx*sx
	if d == 0 {
		return 0
	}
	return (n*sxy - sx*sy) / d
}

// TestSoak runs the edge (in its own process, so its goroutines, heap and descriptors are
// measured alone) under continuous mixed traffic: outbound calls (some recorded, some
// hung up by the consumer) and inbound calls at GOSSIP_SOAK_CPS, each held for a random
// time, with the consumer echoing media back. Every GOSSIP_SOAK_SAMPLE it samples the
// edge's goroutines, heap after GC, open descriptors, live calls and free RTP pairs. It
// requires zero contract violations (signed, ordered callbacks, exactly one ending per
// call, one recording callback per pending recording, valid frames), no resource growth
// over the run (least-squares slope of the steady-state samples, projected over the run,
// within a threshold), and the edge back to its idle baseline once the traffic stops.
func TestSoak(t *testing.T) {
	k := loadSoakKnobs(t)
	spec, agency := newChildSpec(t)
	spec.Stats = true
	spec.Channels = 150
	ch := startChild(t, spec)
	ctl := agency.Control(ch.ready.Control)
	agency.SetStreamBehaviour("", fakeconsumer.StreamBehaviour{Echo: true, DiscardMedia: true})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.11", DisableTCP: true})
	spec2 := trunkSpec(tr, "udp")
	spec2.MaxChannels = 150
	if res, err := ctl.PutTrunk(context.Background(), "soak", spec2); err != nil || res.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT trunk: %v", err)
	}
	const dids = 20
	for i := range dids {
		if code := putDID(t, ctl, fmt.Sprintf("+91800555%04d", i), api.DidPutRequest{TrunkId: "soak"}); code != http.StatusCreated {
			t.Fatalf("PUT DID: %d", code)
		}
	}
	noCapture := simtrunk.Media{Capture: -1}
	target := netipString(ch, spec)

	time.Sleep(2 * time.Second)
	idle := fetchStats(t, ch.ready.Stats)
	t.Logf("idle before: %+v", idle)

	var (
		mu         sync.Mutex
		outIDs     []string
		inbound    atomic.Int64
		started    atomic.Int64
		failures   []string
		wg         sync.WaitGroup
		samples    []soakSample
		stopSample = make(chan struct{})
		sampled    = make(chan struct{})
	)
	fail := func(f string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) < 50 {
			failures = append(failures, fmt.Sprintf(f, args...))
		}
	}
	go func() {
		defer close(sampled)
		tick := time.NewTicker(k.sample)
		defer tick.Stop()
		for {
			select {
			case <-stopSample:
				return
			case <-tick.C:
			}
			s := soakSample{at: time.Now(), childStats: fetchStats(t, ch.ready.Stats), calls: started.Load()}
			mu.Lock()
			samples = append(samples, s)
			mu.Unlock()
			t.Logf("t=%3.0fs calls=%5d live=%3d goroutines=%5d heap=%6.1fMB fds=%4d rtp_free=%d/%d",
				s.at.Sub(samples[0].at.Add(-k.sample)).Seconds(), s.calls, s.Active, s.Goroutines,
				float64(s.HeapAlloc)/(1<<20), s.FDs, s.RTPFree, s.RTPSize)
		}
	}()

	rng := rand.New(rand.NewPCG(seedFromEnv(), 7))
	interval := time.Duration(float64(time.Second) / k.cps)
	end := time.Now().Add(k.duration)
	tick := time.NewTicker(interval)
	for i := 0; time.Now().Before(end); i++ {
		<-tick.C
		hold := k.minHold + time.Duration(rng.Int64N(int64(k.maxHold-k.minHold)+1))
		started.Add(1)
		switch kind := i % 10; {
		case kind < 7:
			n := fmt.Sprintf("+91988%07d", i)
			local := kind == 6
			s := answered(20*time.Millisecond, hold)
			if local {
				s.ByeAfter = 0
			}
			s.Media = noCapture
			tr.SetScript(n, s)
			req := dialReq(agency, "soak", n, n)
			if kind%3 == 0 {
				req.Record = ptr(true)
			}
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				res, err := ctl.Dial(ctx, req, "")
				if err != nil || res.JSON201 == nil {
					code := 0
					if res != nil {
						code = res.StatusCode()
					}
					fail("dial %s: %v %d", n, err, code)
					return
				}
				mu.Lock()
				outIDs = append(outIDs, res.JSON201.Id)
				mu.Unlock()
				if local {
					time.Sleep(hold)
					if _, err := ctl.Hangup(context.Background(), res.JSON201.Id); err != nil {
						fail("hangup %s: %v", n, err)
					}
				}
			})
		default:
			did := fmt.Sprintf("+91800555%04d", i%dids)
			wg.Go(func() {
				c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did, From: "+919812300000",
					Script: simtrunk.Script{Media: noCapture}})
				if err != nil {
					fail("inbound %s: %v", did, err)
					return
				}
				inbound.Add(1)
				st, err := c.WaitState(ctxT(t, 15*time.Second), func(s simtrunk.CallState) bool { return s.Acked || s.Ended })
				if err != nil || !st.Acked {
					fail("inbound %s not answered: %v final %d", did, err, st.FinalCode)
					return
				}
				time.Sleep(hold)
				if err := c.Bye(ctxT(t, 10*time.Second), 16); err != nil {
					fail("inbound BYE %s: %v", did, err)
				}
			})
		}
	}
	tick.Stop()
	wg.Wait()

	// Every call ends; the edge goes back to idle.
	deadline := time.Now().Add(60 * time.Second)
	var after childStats
	for {
		after = fetchStats(t, ch.ready.Stats)
		if after.Active == 0 && after.RTPFree == after.RTPSize {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("edge not idle 60 s after the traffic stopped: %+v", after)
		}
		time.Sleep(500 * time.Millisecond)
	}
	close(stopSample)
	<-sampled

	// Contract: one ending per call, recordings announced once, nothing else wrong.
	recPending := 0
	for _, id := range outIDs {
		ev, err := agency.WaitEventFunc(ctxT(t, 30*time.Second), "hangup", func(ev fakeconsumer.Event) bool {
			return ev.CallID == id && ev.Event == "hangup"
		})
		if err != nil {
			fail("call %s: no hangup (%v)", id, agency.EventNames(id))
			continue
		}
		if n := endings(agency, id); n != 1 {
			fail("call %s: %d endings", id, n)
		}
		if ev.Fields["recording_pending"] == true {
			recPending++
			if _, err := agency.WaitEvent(ctxT(t, 30*time.Second), id, "recording"); err != nil {
				fail("call %s: no recording callback", id)
			}
		}
	}
	inStatus := map[string]int{}
	for wait := time.Now().Add(30 * time.Second); ; {
		clear(inStatus)
		for _, ev := range agency.Events("") {
			if ev.Event == "inbound-status" {
				inStatus[ev.CallID]++
			}
		}
		if len(inStatus) >= int(inbound.Load()) || time.Now().After(wait) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(inStatus) != int(inbound.Load()) {
		fail("%d inbound calls, inbound-status for %d", inbound.Load(), len(inStatus))
	}
	for id, n := range inStatus {
		if n != 1 {
			fail("inbound call %s: %d inbound-status callbacks", id, n)
		}
	}
	for _, v := range agency.TakeViolations() {
		fail("violation: %s", v)
	}
	for _, r := range agency.TakeRejections() {
		fail("rejection: %s", r)
	}
	// Ended dialogues linger 64*T1 (32 s) to absorb retransmissions, with their goroutines:
	// wait for them before comparing with the idle baseline.
	for wait := time.Now().Add(60 * time.Second); ; {
		after = fetchStats(t, ch.ready.Stats)
		if after.Goroutines <= idle.Goroutines+20 || time.Now().After(wait) {
			break
		}
		time.Sleep(time.Second)
	}

	// Summary.
	var b strings.Builder
	fmt.Fprintf(&b, "\nsoak: %v at %.1f CPS, hold %v–%v: %d calls (%d outbound, %d inbound, %d recordings)\n",
		k.duration, k.cps, k.minHold, k.maxHold, started.Load(), len(outIDs), inbound.Load(), recPending)
	fmt.Fprintf(&b, "%8s %7s %6s %11s %9s %6s %10s\n", "t", "calls", "live", "goroutines", "heap MB", "fds", "rtp free")
	t0 := samples[0].at.Add(-k.sample)
	for _, s := range samples {
		fmt.Fprintf(&b, "%7.0fs %7d %6d %11d %9.1f %6d %6d/%d\n", s.at.Sub(t0).Seconds(), s.calls, s.Active, s.Goroutines,
			float64(s.HeapAlloc)/(1<<20), s.FDs, s.RTPFree, s.RTPSize)
	}
	fmt.Fprintf(&b, "idle before: goroutines %d, heap %.1f MB, fds %d; idle after: goroutines %d, heap %.1f MB, fds %d\n",
		idle.Goroutines, float64(idle.HeapAlloc)/(1<<20), idle.FDs, after.Goroutines, float64(after.HeapAlloc)/(1<<20), after.FDs)

	// Drift: skip the ramp-up (the first 60 s: calls fill up, and ended dialogues linger for
	// 32 s), fit a line, project it over the run.
	var steady []soakSample
	for _, s := range samples {
		if s.at.Sub(t0) >= 60*time.Second {
			steady = append(steady, s)
		}
	}
	if len(steady) >= 4 {
		xs := make([]float64, len(steady))
		for i, s := range steady {
			xs[i] = s.at.Sub(t0).Minutes()
		}
		span := xs[len(xs)-1] - xs[0]
		check := func(name string, ys []float64, floor, frac float64) {
			mean := 0.0
			for _, y := range ys {
				mean += y
			}
			mean /= float64(len(ys))
			sl := slope(xs, ys)
			growth := sl * span
			limit := math.Max(floor, frac*mean)
			fmt.Fprintf(&b, "%-11s mean %10.1f slope %+9.2f/min projected %+9.1f over %.1f min (limit %.1f)\n", name, mean, sl, growth, span, limit)
			if growth > limit {
				fail("%s grows: %+.2f/min, %+.1f over the run (limit %.1f)", name, sl, growth, limit)
			}
		}
		g, h, f, p := make([]float64, len(steady)), make([]float64, len(steady)), make([]float64, len(steady)), make([]float64, len(steady))
		for i, s := range steady {
			g[i], h[i], f[i], p[i] = float64(s.Goroutines), float64(s.HeapAlloc)/(1<<20), float64(s.FDs), float64(s.RTPSize-s.RTPFree)
		}
		check("goroutines", g, 100, 0.25)
		check("heap MB", h, 8, 0.25)
		check("fds", f, 30, 0.25)
		check("rtp in use", p, 15, 0.5)
	} else {
		fmt.Fprintf(&b, "too few steady samples (%d) for a drift check; run longer than 100 s\n", len(steady))
	}
	// Back to idle: what a leak would leave behind.
	if after.Goroutines > idle.Goroutines+20 {
		fail("goroutines idle %d after vs %d before", after.Goroutines, idle.Goroutines)
	}
	if after.FDs > idle.FDs+10 {
		fail("fds idle %d after vs %d before", after.FDs, idle.FDs)
	}
	if float64(after.HeapAlloc) > 1.5*float64(idle.HeapAlloc)+16<<20 {
		fail("heap idle %.1f MB after vs %.1f MB before", float64(after.HeapAlloc)/(1<<20), float64(idle.HeapAlloc)/(1<<20))
	}
	t.Log(b.String())
	if after.Goroutines > idle.Goroutines+20 {
		if res, err := http.Get(ch.ready.Stats + "?stacks=1"); err == nil { //nolint:noctx // loopback
			dump, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			t.Logf("edge goroutines after the run:\n%s", topStacks(string(dump), 20))
		}
	}
	for _, f := range failures {
		t.Error(f)
	}
}

// netipString is the child edge's SIP UDP address.
func netipString(_ *childEdge, spec childSpec) string {
	return fmt.Sprintf("127.0.0.1:%d", spec.SIPPort)
}

func seedFromEnv() uint64 {
	s := uint64(20261209)
	if v := os.Getenv("GOSSIP_CHAOS_SEED"); v != "" {
		_, _ = fmt.Sscan(v, &s)
	}
	return s
}

// topStacks summarises a goroutine dump by each goroutine's top frame and creator.
func topStacks(dump string, n int) string {
	count := map[string]int{}
	for _, g := range strings.Split(dump, "\n\n") {
		lines := strings.Split(strings.TrimSpace(g), "\n")
		if len(lines) < 2 {
			continue
		}
		key := stackFrame(lines[1])
		for _, l := range lines {
			if strings.HasPrefix(l, "created by ") {
				key += "  <- " + stackFrame(strings.TrimPrefix(l, "created by "))
			}
		}
		count[key]++
	}
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return count[b] - count[a] })
	var b strings.Builder
	for i, k := range keys {
		if i == n {
			break
		}
		fmt.Fprintf(&b, "%6d %s\n", count[k], k)
	}
	return b.String()
}

// stackFrame strips the arguments and goroutine number from a stack line.
func stackFrame(l string) string {
	l = strings.TrimSpace(l)
	if i := strings.LastIndex(l, "("); i > 0 && strings.HasSuffix(l, ")") {
		l = l[:i]
	}
	if i := strings.Index(l, " in goroutine"); i > 0 {
		l = l[:i]
	}
	return l
}
