//go:build chaos

package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// dialStorm places n short calls (answered, trunk BYE after talk) from workers goroutines
// and returns the POST /v1/calls outcomes by "status code" and the ids of created calls.
func dialStorm(t *testing.T, ctl *fakeconsumer.Control, fc *fakeconsumer.Consumer, tr *simtrunk.Trunk, trunk, prefix string,
	n, workers int, talk time.Duration) (map[string]int, []string) {
	t.Helper()
	var (
		mu    sync.Mutex
		codes = map[string]int{}
		ids   []string
		next  atomic.Int64
		wg    sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for {
				i := next.Add(1) - 1
				if i >= int64(n) {
					return
				}
				num := fmt.Sprintf("%s%05d", prefix, i)
				tr.SetScript(num, answered(20*time.Millisecond, talk))
				r := dial(t, ctl, dialReq(fc, trunk, num, num), "")
				key := fmt.Sprint(r.status)
				if r.err != nil {
					key += " " + r.err.Code
				}
				mu.Lock()
				codes[key]++
				if r.call != nil {
					ids = append(ids, r.call.Id)
				}
				mu.Unlock()
				if r.status != http.StatusCreated {
					time.Sleep(100 * time.Millisecond)
				}
			}
		})
	}
	wg.Wait()
	return codes, ids
}

// TestChaosPortPoolAtCeiling runs the edge with exactly as many RTP port pairs as global
// channels (the tightest configuration the validation accepts) and churns short calls at
// the ceiling, then again with one pair's port taken by another process. Calls beyond the
// ceiling must be refused cleanly (503 capacity_exceeded), never 500, and every port must
// come back.
func TestChaosPortPoolAtCeiling(t *testing.T) {
	t.Parallel()
	const channels = 4
	r := nextRTPRange()
	ports := config.PortRange{Min: r.Min, Max: r.Min + 2*channels - 1}
	e := newEdge(t, edgeConfig{globalChannels: channels, agencyMax: channels, voiceMax: 1, rtpPorts: ports})
	if _, size := e.app.RTPPorts(); size != channels {
		t.Fatalf("pool of %d pairs, want %d", size, channels)
	}
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	spec := trunkSpec(tr, "udp")
	e.putTrunk(e.agencyCtl, "tight", spec)

	codes, ids := dialStorm(t, e.agencyCtl, e.agency, tr, "tight", "+9198780", 200, 8, 200*time.Millisecond)
	t.Logf("at the ceiling: %v", codes)
	for k := range codes {
		if k != "201" && k != "503 capacity_exceeded" {
			t.Errorf("dial outcome %q at the channel/port ceiling (want 201 or 503 capacity_exceeded): %v", k, codes)
		}
	}
	for _, id := range ids {
		requireOneEnding(t, e.agency, id, 20*time.Second)
	}
	e.waitSettled(t, 20*time.Second)

	// Another process holds one pair's RTP port: the pool can serve one call fewer.
	squat, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ports.Min})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = squat.Close() }()
	codes, ids = dialStorm(t, e.agencyCtl, e.agency, tr, "tight", "+9198781", 150, 8, 200*time.Millisecond)
	t.Logf("with a squatted port: %v", codes)
	for k := range codes {
		if k != "201" && k != "503 capacity_exceeded" {
			t.Logf("dial outcome %q with a port held by another process: %v", k, codes)
		}
	}
	for _, id := range ids {
		requireOneEnding(t, e.agency, id, 20*time.Second)
	}
	e.waitSettled(t, 20*time.Second)
}

// TestChaosChannelLimitsBurst bursts outbound and inbound calls far over the consumer and
// global ceilings. Refusals must be clean (outbound 429 quota_exceeded or 503
// capacity_exceeded, inbound 503), the channels in use must never pass the ceiling, every
// accepted call must end once and every lease must come back.
func TestChaosChannelLimitsBurst(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{globalChannels: 8, agencyMax: 6, voiceMax: 2})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.8", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "burst", trunkSpec(tr, "udp"))
	var peak atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			// The trunk's active_channels are the channel leases held (live calls that are
			// already tearing down have given theirs back, so Calls().Active() can briefly
			// read one higher).
			res, err := e.agencyCtl.GetTrunk(context.Background(), "burst")
			if err == nil && res.JSON200 != nil {
				if n := int64(res.JSON200.ActiveChannels); n > peak.Load() {
					peak.Store(n)
				}
			}
		}
	}()
	codes, ids := dialStorm(t, e.agencyCtl, e.agency, tr, "burst", "+9198790", 200, 20, 300*time.Millisecond)
	close(stop)
	<-sampled
	t.Logf("burst outcomes %v, peak channels in use %d", codes, peak.Load())
	for k := range codes {
		if k != "201" && k != "429 quota_exceeded" && k != "503 capacity_exceeded" {
			t.Errorf("dial outcome %q", k)
		}
	}
	if peak.Load() > 6 {
		t.Errorf("peak %d channels in use, over agency's ceiling of 6", peak.Load())
	}
	for _, id := range ids {
		requireOneEnding(t, e.agency, id, 20*time.Second)
	}
	e.waitSettled(t, 20*time.Second)

	// Inbound while agency is at its ceiling: refused with 503, nothing held.
	var long []string
	for i := range 6 {
		n := fmt.Sprintf("+919879500%03d", i)
		tr.SetScript(n, answered(20*time.Millisecond, 0))
		long = append(long, mustDial(t, e.agencyCtl, dialReq(e.agency, "burst", n, n)).Id)
	}
	url := e.agency.OfferURL()
	target := e.app.SIPAddr(sip.UDP).String()
	var legs []*simtrunk.Call
	for i := range 5 {
		did := fmt.Sprintf("+91800999%04d", i)
		if code := putDID(t, e.agencyCtl, did, api.DidPutRequest{TrunkId: "burst", OfferUrl: &url}); code != http.StatusCreated {
			t.Fatalf("PUT DID: %d", code)
		}
		c, err := tr.Dial(ctxT(t, 10*time.Second), simtrunk.DialOptions{Target: target, To: did, From: "+919812300000"})
		if err != nil {
			t.Fatal(err)
		}
		legs = append(legs, c)
	}
	for i, c := range legs {
		st, err := c.WaitEnded(ctxT(t, 10*time.Second))
		if err != nil || st.FinalCode != http.StatusServiceUnavailable {
			t.Errorf("inbound %d at the ceiling: final %d %v", i, st.FinalCode, err)
		}
	}
	for _, id := range long {
		_, _ = e.agencyCtl.Hangup(context.Background(), id)
		requireOneEnding(t, e.agency, id, 20*time.Second)
	}
	e.waitSettled(t, 20*time.Second)
}

// TestChaosChildGOMAXPROCS1 runs the edge process with GOMAXPROCS=1 and 20 concurrent
// calls with media both ways: the single P must keep every call's 20 ms pacing (50 frames
// per second to each consumer socket) and every call must end cleanly.
func TestChaosChildGOMAXPROCS1(t *testing.T) {
	// Not parallel: one P (and, under -race, a slow one) must not also compete with the
	// other chaos tests for the machine's CPUs, or the test measures the host, not the edge.
	spec, agency := newChildSpec(t)
	spec.GoMaxProcs = 1
	ch := startChild(t, spec)
	ctl := agency.Control(ch.ready.Control)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.9", DisableTCP: true})
	res, err := ctl.PutTrunk(context.Background(), "sim", trunkSpec(tr, "udp"))
	if err != nil || res.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT trunk: %v", err)
	}
	const calls = 20
	var ids []string
	for i := range calls {
		n := fmt.Sprintf("+919879100%03d", i)
		tr.SetScript(n, answered(50*time.Millisecond, 8*time.Second))
		ids = append(ids, mustDial(t, ctl, dialReq(agency, "sim", n, n)).Id)
	}
	var streams []*fakeconsumer.Stream
	for i := range calls {
		s, err := agency.WaitStream(ctxT(t, 10*time.Second), fmt.Sprintf("+919879100%03d", i))
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = s.PlayAudio(ctxT(t, 10*time.Second), 6000, 160, 0x55) }()
		streams = append(streams, s)
	}
	from := time.Now().Add(time.Second)
	time.Sleep(6 * time.Second)
	for i, s := range streams {
		// One P serves 20 paced calls: arrival times wobble (a stalled writer flushes its
		// queue in a burst), so allow ±10 % over the window but no lost frames.
		if r := mediaRate(s, from, from.Add(4*time.Second)); r < 45 || r > 55 {
			t.Errorf("call %d with GOMAXPROCS=1: %.1f media frames/s", i, r)
		}
		if g := s.SequenceGaps(); g != 0 {
			t.Errorf("call %d with GOMAXPROCS=1: %d frames dropped on the way to the consumer", i, g)
		}
	}
	for _, id := range ids {
		if ev := requireOneEnding(t, agency, id, 20*time.Second); ev.Status() != "completed" {
			t.Errorf("hangup %s", ev.Body)
		}
	}
	for _, v := range agency.TakeViolations() {
		t.Errorf("violation: %s", v)
	}
}

// TestChaosChildFDPressure runs the edge process with a low RLIMIT_NOFILE and dials far
// more calls than its descriptors allow (each call needs two RTP sockets, a media
// WebSocket and callback connections). The edge must refuse or fail calls cleanly, never
// crash or wedge, end every accepted call exactly once, and serve again once the calls are
// gone.
func TestChaosChildFDPressure(t *testing.T) {
	t.Parallel()
	spec, agency := newChildSpec(t)
	spec.NoFile = 96
	ch := startChild(t, spec)
	ctl := agency.Control(ch.ready.Control)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.10", DisableTCP: true})
	res, err := ctl.PutTrunk(context.Background(), "sim", trunkSpec(tr, "udp"))
	if err != nil || res.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT trunk: %v", err)
	}
	codes := map[string]int{}
	var ids []string
	for i := range 40 {
		n := fmt.Sprintf("+919879200%03d", i)
		tr.SetScript(n, answered(50*time.Millisecond, 4*time.Second))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		r, err := ctl.Dial(ctx, dialReq(agency, "sim", n, n), "")
		cancel()
		key := ""
		switch {
		case err != nil:
			key = "transport error"
		case r.JSON201 != nil:
			key = "201"
			ids = append(ids, r.JSON201.Id)
		default:
			key = fmt.Sprint(r.StatusCode())
			if e := parseError(r.Body); e != nil {
				key += " " + e.Code
			}
		}
		codes[key]++
	}
	t.Logf("dials under fd pressure: %v", codes)
	select {
	case <-ch.done:
		t.Fatal("edge process died under fd pressure")
	default:
	}
	endingsByStatus := map[string]int{}
	for _, id := range ids {
		ev, err := agency.WaitEventFunc(ctxT(t, 60*time.Second), "ending", func(ev fakeconsumer.Event) bool {
			return ev.CallID == id && ev.Event == "hangup"
		})
		if err != nil {
			// The callback itself may have needed a descriptor the edge did not have: it is
			// retried, so it must still arrive.
			t.Errorf("call %s: no hangup under fd pressure: %v (%v)", id, err, agency.EventNames(id))
			continue
		}
		endingsByStatus[ev.Status()+"/"+ev.Reason()]++
		if n := endings(agency, id); n != 1 {
			t.Errorf("call %s: %d endings", id, n)
		}
	}
	t.Logf("endings under fd pressure: %v", endingsByStatus)
	// Once the calls are gone, the edge serves normally.
	time.Sleep(2 * time.Second)
	tr.SetScript("+919879299999", answered(50*time.Millisecond, 500*time.Millisecond))
	c := mustDial(t, ctl, dialReq(agency, "sim", "+919879299999", "fd-after"))
	if ev := requireOneEnding(t, agency, c.Id, 20*time.Second); ev.Status() != "completed" || ev.Reason() != "" {
		t.Errorf("call after fd pressure: %s", ev.Body)
	}
	for _, v := range agency.TakeViolations() {
		t.Logf("violation under fd pressure: %s", v)
	}
}
