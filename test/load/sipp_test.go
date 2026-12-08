//go:build load

package load

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/test/fakeconsumer"
)

// goroutineSlack is how many goroutines above the pre-edge baseline may remain once the
// edge and the consumer are stopped (runtime and net/http background goroutines).
const goroutineSlack = 10

// watchGoroutines records the goroutine count now and checks, after every later cleanup
// (edge stop, consumer close) has run, that it came back.
func watchGoroutines(t *testing.T) {
	base := runtime.NumGoroutine()
	t.Cleanup(func() { checkGoroutines(t, base, goroutineSlack) })
}

// sippTrunk is a trunk PUT body pointing at SIPp on 127.0.0.1:port over UDP, IP-auth.
func sippTrunk(port int, k knobs) api.TrunkPutRequest {
	return api.TrunkPutRequest{
		Host: "127.0.0.1", Port: &port, Transport: "udp",
		Auth:           api.TrunkAuthInput{Mode: "ip"},
		NumberFormat:   "e164_plus",
		CallerIdHeader: "from",
		MaxChannels:    channels,
		Cps:            float32(min(1000, k.cps*2+10)),
		Options:        &api.TrunkOptions{Enabled: ptr(false)},
	}
}

func (e *edge) putTrunk(t *testing.T, id string, spec api.TrunkPutRequest) {
	t.Helper()
	res, err := e.ctl.PutTrunk(context.Background(), id, spec)
	if err != nil {
		t.Fatalf("PUT trunk %s: %v", id, err)
	}
	if res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK {
		t.Fatalf("PUT trunk %s: %d %s", id, res.StatusCode(), res.Body)
	}
}

// waitBound waits until something listens on UDP 127.0.0.1:port (SIPp started).
func waitBound(t *testing.T, r *sippRun, port int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(busyPorts(config.PortRange{Min: port, Max: port})) == 0 {
		select {
		case <-r.done:
			t.Fatalf("sipp exited before binding %d: %v\n%s", port, r.err, r.report())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("sipp did not bind %d\n%s", port, r.report())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// outboundResult is what one dialled call saw.
type outboundResult struct {
	status      int
	body        string
	callID      string
	to201       time.Duration
	toAnswer    time.Duration
	hangupCode  int
	hangup      fakeconsumer.Event
	err         error
	postedAt    time.Time
	mediaFrames int
}

// TestOutboundLoad dials calls through POST /v1/calls at a fixed rate to SIPp playing the
// trunk (UAS: 180, 200 with PCMA, RTP echo), holds each, hangs up with DELETE and checks
// that every call completed cleanly and the edge returned to idle.
func TestOutboundLoad(t *testing.T) {
	bin := requireSIPp(t)
	k := loadKnobs(t)
	watchGoroutines(t)
	e := newEdge(t)

	base := freeUDPPorts(t, sippPorts[0], sippPorts[1], 6)
	sipPort, mediaPort := base, base+2
	uas := startSIPp(t, bin, "uas.xml",
		"-i", "127.0.0.1", "-p", strconv.Itoa(sipPort),
		"-mi", "127.0.0.1", "-min_rtp_port", strconv.Itoa(mediaPort), "-max_rtp_port", strconv.Itoa(mediaPort+3), "-rtp_echo",
		"-m", strconv.Itoa(k.calls), "-aa")
	waitBound(t, uas, sipPort)
	e.putTrunk(t, "sipp", sippTrunk(sipPort, k))

	interval := time.Duration(float64(time.Second) / k.cps)
	results := make([]outboundResult, k.calls)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range k.calls {
		if d := time.Until(start.Add(time.Duration(i) * interval)); d > 0 {
			time.Sleep(d)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = e.outboundCall(i, k.hold)
		}()
	}
	lastPost := time.Now()
	wg.Wait()
	elapsed := time.Since(start)

	code, werr := uas.wait(60 * time.Second)

	var to201, toAnswer []time.Duration
	failures := 0
	for i, r := range results {
		switch {
		case r.status != http.StatusCreated:
			failures++
			t.Errorf("call %d: POST %d %s", i, r.status, r.body)
		case r.err != nil:
			failures++
			t.Errorf("call %d (%s): %v; events %v", i, r.callID, r.err, e.consumer.EventNames(r.callID))
		case r.hangup.Status() != "completed" || r.hangup.String("ended_by") != "local":
			failures++
			t.Errorf("call %d (%s): hangup %s", i, r.callID, r.hangup.Body)
		case r.hangupCode != http.StatusAccepted:
			failures++
			t.Errorf("call %d (%s): DELETE %d", i, r.callID, r.hangupCode)
		}
		if r.status == http.StatusCreated {
			to201 = append(to201, r.to201)
		}
		if r.toAnswer > 0 {
			toAnswer = append(toAnswer, r.toAnswer)
		}
	}
	noMedia := 0
	for _, r := range results {
		if r.err == nil && r.mediaFrames == 0 {
			noMedia++
		}
	}
	if noMedia > 0 {
		t.Errorf("%d calls carried no trunk audio to the consumer", noMedia)
	}

	if werr != nil || code != 0 {
		t.Errorf("sipp UAS exit %d %v\n%s", code, werr, uas.report())
	} else if el := uas.errorLog(); el != "" {
		t.Errorf("sipp UAS saw unexpected messages:\n%s", el)
	}

	e.waitIdle(t, 30*time.Second)
	m := e.metrics(t)
	invites, _ := metricSum(m, "sip_invites_total", `direction="outbound"`)
	rtpIn, _ := metricSum(m, "sip_rtp_packets_received_total")
	rtpOut, _ := metricSum(m, "sip_rtp_packets_sent_total")
	lost, _ := metricSum(m, "sip_rtp_packets_lost_total")
	dropped, _ := metricSum(m, "sip_callbacks_dropped_total")
	retried, _ := metricSum(m, "sip_callbacks_retried_total")
	wsDropped, _ := metricSum(m, "sip_media_ws_dropped_frames_total")
	if int(invites) != k.calls {
		t.Errorf("sip_invites_total{outbound} = %v, want %d", invites, k.calls)
	}
	if dropped != 0 {
		t.Errorf("sip_callbacks_dropped_total = %v", dropped)
	}
	checkRTPPortsFree(t, e.cfg.RTPPorts)
	for _, v := range e.consumer.Violations() {
		t.Errorf("consumer contract violation: %s", v)
	}
	for _, r := range e.consumer.Rejections() {
		t.Errorf("consumer signature rejection: %s", r)
	}

	posted := float64(k.calls-1) / lastPost.Sub(start).Seconds()
	t.Logf("OUTBOUND calls=%d failed=%d target_cps=%.1f achieved_cps=%.1f hold=%v wall=%v",
		k.calls, failures, k.cps, posted, k.hold, elapsed.Round(time.Millisecond))
	t.Logf("OUTBOUND POST->201      %s", summary(to201))
	t.Logf("OUTBOUND POST->answer   %s", summary(toAnswer))
	t.Logf("OUTBOUND rtp_rx=%v rtp_tx=%v rtp_lost=%v callbacks_retried=%v callbacks_dropped=%v ws_dropped_frames=%v sipp_exit=%d",
		rtpIn, rtpOut, lost, retried, dropped, wsDropped, code)
}

// outboundCall dials one call, waits for the answer, holds, hangs up and waits for the
// hangup callback.
func (e *edge) outboundCall(i int, hold time.Duration) (r outboundResult) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	number := fmt.Sprintf("+91982%07d", i+1)
	label := fmt.Sprintf("out-%d", i)
	r.postedAt = time.Now()
	res, err := e.ctl.Dial(ctx, api.CallCreateRequest{
		To: number, From: fromNum, TrunkId: "sipp", StreamUrl: e.consumer.StreamURL(label),
	}, "")
	r.to201 = time.Since(r.postedAt)
	if err != nil {
		r.status, r.body = -1, err.Error()
		return r
	}
	r.status, r.body = res.StatusCode(), string(res.Body)
	if res.JSON201 == nil {
		return r
	}
	r.callID = res.JSON201.Id
	ans, err := e.consumer.WaitEvent(ctx, r.callID, "answer")
	if err != nil {
		r.err = fmt.Errorf("no answer callback: %w", err)
		return r
	}
	r.toAnswer = ans.ReceivedAt.Sub(r.postedAt)
	time.Sleep(hold)
	if s, err := e.consumer.StreamForCall(ctx, r.callID); err == nil {
		r.mediaFrames = s.Count("media")
	}
	del, err := e.ctl.Hangup(ctx, r.callID)
	if err != nil {
		r.err = fmt.Errorf("DELETE: %w", err)
		return r
	}
	r.hangupCode = del.StatusCode()
	r.hangup, err = e.consumer.WaitHangup(ctx, r.callID)
	if err != nil {
		r.err = fmt.Errorf("no hangup callback: %w", err)
	}
	return r
}

// TestInboundLoad has SIPp (UAC) call a DID on the edge at a fixed rate; the consumer
// answers every offer with a stream that echoes audio, and SIPp hangs up after the hold.
func TestInboundLoad(t *testing.T) {
	bin := requireSIPp(t)
	k := loadKnobs(t)
	watchGoroutines(t)
	e := newEdge(t)

	base := freeUDPPorts(t, sippPorts[0], sippPorts[1], 6)
	sipPort, mediaPort := base, base+2
	spec := sippTrunk(sipPort, k)
	spec.InboundSourceCidrs = &[]string{"127.0.0.1/32"}
	e.putTrunk(t, "sipp-in", spec)
	const did = "+918000000001"
	offerURL := e.consumer.OfferURL()
	res, err := e.ctl.PutDID(context.Background(), did, api.DidPutRequest{TrunkId: "sipp-in", OfferUrl: &offerURL})
	if err != nil || res.StatusCode() != http.StatusCreated {
		t.Fatalf("PUT DID: %v %d %s", err, res.StatusCode(), res.Body)
	}

	target := e.app.SIPAddr(sip.UDP).String()
	start := time.Now()
	uac := startSIPp(t, bin, "uac.xml", target,
		"-s", did,
		"-i", "127.0.0.1", "-p", strconv.Itoa(sipPort),
		"-mi", "127.0.0.1", "-min_rtp_port", strconv.Itoa(mediaPort), "-max_rtp_port", strconv.Itoa(mediaPort+3), "-rtp_echo",
		"-r", strconv.FormatFloat(k.cps, 'f', -1, 64), "-rp", "1000",
		"-l", strconv.Itoa(channels), "-m", strconv.Itoa(k.inboundCalls),
		"-d", strconv.Itoa(int(k.hold/time.Millisecond)),
		"-trace_rtt", "-rtt_freq", "1", "-timer_resol", "1", "-aa")
	code, werr := uac.wait(time.Duration(float64(k.inboundCalls)/k.cps*float64(time.Second)) + k.hold + 60*time.Second)
	elapsed := time.Since(start)
	if werr != nil || code != 0 {
		t.Errorf("sipp UAC exit %d %v\n%s", code, werr, uac.report())
	} else if el := uac.errorLog(); el != "" {
		t.Errorf("sipp UAC saw unexpected messages:\n%s", el)
	}

	// Every call ends with one inbound-status: completed, ended by the caller.
	var statuses []fakeconsumer.Event
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		statuses = statuses[:0]
		for _, x := range e.consumer.Events("") {
			if x.Event == "inbound-status" {
				statuses = append(statuses, x)
			}
		}
		if len(statuses) >= k.inboundCalls {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("inbound-status callbacks: %d of %d", len(statuses), k.inboundCalls)
			break
		}
	}
	failures := 0
	for _, ev := range statuses {
		if ev.Status() != "completed" || ev.String("ended_by") != "remote" {
			failures++
			t.Errorf("inbound-status %s", ev.Body)
		}
	}
	offers := 0
	offerAt := map[string]time.Time{}
	for _, x := range e.consumer.Events("") {
		if x.Offer {
			offers++
			offerAt[x.CallID] = x.ReceivedAt
		}
	}
	if offers != k.inboundCalls {
		t.Errorf("offers %d, want %d", offers, k.inboundCalls)
	}
	noMedia := 0
	var offerToStart []time.Duration // offer received → media WebSocket start frame
	for _, s := range e.consumer.Streams() {
		if s.Count("media") == 0 {
			noMedia++
		}
		if fr := s.Frames(); len(fr) > 0 && fr[0].Event == "start" && !offerAt[s.CallID()].IsZero() {
			offerToStart = append(offerToStart, fr[0].ReceivedAt.Sub(offerAt[s.CallID()]))
		}
	}
	if n := len(e.consumer.Streams()); n != k.inboundCalls {
		t.Errorf("media streams %d, want %d", n, k.inboundCalls)
	}
	if noMedia > 0 {
		t.Errorf("%d inbound calls carried no caller audio to the consumer", noMedia)
	}

	e.waitIdle(t, 30*time.Second)
	m := e.metrics(t)
	invites, _ := metricSum(m, "sip_invites_total", `direction="inbound"`)
	rtpIn, _ := metricSum(m, "sip_rtp_packets_received_total")
	rtpOut, _ := metricSum(m, "sip_rtp_packets_sent_total")
	dropped, _ := metricSum(m, "sip_callbacks_dropped_total")
	if int(invites) != k.inboundCalls {
		t.Errorf("sip_invites_total{inbound} = %v, want %d", invites, k.inboundCalls)
	}
	if dropped != 0 {
		t.Errorf("sip_callbacks_dropped_total = %v", dropped)
	}
	checkRTPPortsFree(t, e.cfg.RTPPorts)

	rtt := readRTT(t, uac.dir)
	t.Logf("INBOUND calls=%d failed=%d target_cps=%.1f hold=%v wall=%v sipp_exit=%d",
		k.inboundCalls, failures, k.cps, k.hold, elapsed.Round(time.Millisecond), code)
	// SIPp's rtd has millisecond resolution and a coarse internal clock: indicative only.
	t.Logf("INBOUND INVITE->200 (sipp rtd, ms clock) %s", summary(rtt))
	t.Logf("INBOUND offer->ws start %s", summary(offerToStart))
	t.Logf("INBOUND rtp_rx=%v rtp_tx=%v callbacks_dropped=%v", rtpIn, rtpOut, dropped)
}

// readRTT reads SIPp's per-call response times (-trace_rtt) from dir.
func readRTT(t *testing.T, dir string) []time.Duration {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*_rtt.csv"))
	var out []time.Duration
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Logf("rtt: %v", err)
			continue
		}
		r := csv.NewReader(fh)
		r.Comma = ';'
		r.FieldsPerRecord = -1
		rows, err := r.ReadAll()
		_ = fh.Close()
		if err != nil {
			t.Logf("rtt %s: %v", f, err)
		}
		for _, row := range rows {
			if len(row) < 2 {
				continue
			}
			ms, err := strconv.ParseFloat(strings.TrimSpace(row[1]), 64)
			if err != nil {
				continue // header
			}
			out = append(out, time.Duration(ms*float64(time.Millisecond)))
		}
	}
	return out
}
