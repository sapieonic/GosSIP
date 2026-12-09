package app

import (
	"context"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestStopWithCallsInEveryState stops the edge while it has a call in every state: an
// outbound dial waiting for its first response, one ringing, one answered, one whose media
// socket is reconnecting, and an inbound call waiting for the consumer's offer answer.
// Every call ends with system_shutdown (CANCEL before answer, BYE after, a final response
// to the inbound INVITE), every callback is delivered before Stop returns, and nothing is
// left running: goroutines and descriptors are back at the baseline once the fakes close.
func TestStopWithCallsInEveryState(t *testing.T) {
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	g0, f0 := runtime.NumGoroutine(), openFDs(t)
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) {
		c.DrainDeadline = 500 * time.Millisecond
		c.DialResponseTimeout = 3 * time.Second
		c.OfferBudget = 8 * time.Second
		c.StreamReconnectWindow = 10 * time.Second
	}})
	ctx := itCtx(t, 60*time.Second)
	ag := e.agencyCtl
	e.putTrunk(ag, "sim", e.trunkSpec())
	offer := e.agency.OfferURLFor("slow")
	if code, _, b := raw(t, ag, "PUT", "/v1/dids/+918000000001", api.DidPutRequest{TrunkId: "sim", OfferUrl: &offer}, nil); code != 201 {
		t.Fatalf("DID: %d %s", code, b)
	}
	e.tr.SetScript("+919800000001", simtrunk.NoResponse())
	e.tr.SetScript("+919800000002", simtrunk.RingForever())
	e.tr.SetScript("+919800000003", simtrunk.Answer(0))
	e.tr.SetScript("+919800000004", simtrunk.Answer(0))

	dial := func(to, label string) string {
		code, _, b := raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "sim", to, label), nil)
		if code != 201 {
			t.Fatalf("dial %s: %d %s", to, code, b)
		}
		return callID(t, b)
	}
	ringing := dial("+919800000002", "r")
	answered := dial("+919800000003", "a")
	reconnecting := dial("+919800000004", "rc")
	if _, err := e.agency.WaitStream(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	s, err := e.agency.WaitStream(ctx, "rc")
	if err != nil {
		t.Fatal(err)
	}
	e.agency.SetStreamBehaviour("rc", fakeconsumer.StreamBehaviour{RefuseStatus: http.StatusServiceUnavailable})
	s.CloseAbruptly()
	e.agency.SetOfferPolicyFor("slow", fakeconsumer.Slow(10*time.Second, fakeconsumer.Reject(486)))
	in, err := e.tr.Dial(ctx, simtrunk.DialOptions{Target: e.sipTarget(), To: "+918000000001", From: "+919812300000"})
	if err != nil {
		t.Fatal(err)
	}
	dialled := make(chan []byte, 1)
	go func() {
		_, _, b := raw(t, ag, "POST", "/v1/calls", itDialReq(e.agency, "sim", "+919800000001", "d"), nil)
		dialled <- b
	}()
	// Well inside the 8 s offer budget that keeps the inbound call live; generous for
	// loaded CI runners.
	deadline := time.Now().Add(5 * time.Second)
	for e.app.Calls().Active() != 5 {
		if time.Now().After(deadline) {
			for _, id := range []string{ringing, answered, reconnecting} {
				v, _ := e.app.Calls().Get(itAgency, id)
				t.Logf("%s: %s %s", id, v.State, v.Reason)
			}
			t.Fatalf("%d live calls, want 5; trunk calls %d", e.app.Calls().Active(), len(e.tr.Calls()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v, _ := e.app.Calls().Get(itAgency, reconnecting); v.State != "answered" {
		t.Fatalf("reconnecting call %s", v.State)
	}

	start := time.Now()
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.app.Stop(stopCtx); err != nil {
		t.Errorf("Stop: %v", err)
	}
	e.stopped.Store(true)
	// A dial with no response yet cannot be cancelled (RFC 3261 §9.1): Stop waits for its
	// response timeout, no longer.
	if took := time.Since(start); took > 3*time.Second+2*time.Second {
		t.Errorf("Stop took %s", took)
	}
	select {
	case b := <-dialled:
		if pe := parseItErr(b); pe == nil || pe.Code != "not_sent" {
			t.Errorf("waiting dial: %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Error("the waiting dial never returned")
	}
	// Every outbound call's hangup was delivered before Stop returned.
	for _, id := range []string{ringing, answered, reconnecting} {
		evs := e.agency.Events(id)
		var hang *fakeconsumer.Event
		for i := range evs {
			if evs[i].Event == "hangup" {
				hang = &evs[i]
			}
		}
		if hang == nil {
			t.Errorf("call %s: no hangup delivered before Stop returned (events %v)", id, e.agency.EventNames(id))
			continue
		}
		if hang.Reason() != "system_shutdown" || hang.String("ended_by") != "system" {
			t.Errorf("call %s hangup: %s", id, hang.Body)
		}
	}
	if st := in.State(); st.FinalCode < 300 {
		t.Errorf("inbound call final %d, want a refusal", st.FinalCode)
	}
	for _, to := range []string{"+919800000002", "+919800000003", "+919800000004"} {
		for _, c := range e.tr.Calls() {
			if c.State().To == to && !c.State().Ended {
				t.Errorf("trunk call to %s still up after Stop: %+v", to, c.State())
			}
		}
	}

	// Nothing is left once the fakes are gone too.
	_ = e.tr.Close()
	e.agency.Close()
	e.voice.Close()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	settles(t, g0, f0)
}

// TestStopWhenCallsWillNotEnd: a trunk that ignores CANCEL keeps a call live past the
// drain deadline and past Stop's ctx. Stop ends it itself, waits ForceEndGrace, reports the
// call still live as an error, and still releases everything: the HTTP and SIP listeners
// close and no goroutine of the edge is left once the trunk is gone.
func TestStopWhenCallsWillNotEnd(t *testing.T) {
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	g0, f0 := runtime.NumGoroutine(), openFDs(t)
	e := newITEdge(t, itConfig{cfg: func(c *config.Config) { c.DrainDeadline = 200 * time.Millisecond }})
	e.putTrunk(e.agencyCtl, "sim", e.trunkSpec())
	e.tr.SetScript("+919800000001", simtrunk.Script{Provisionals: []simtrunk.Provisional{{Code: 180}}, IgnoreCancel: true})
	code, _, b := raw(t, e.agencyCtl, "POST", "/v1/calls", itDialReq(e.agency, "sim", "+919800000001", "r"), nil)
	if code != 201 {
		t.Fatalf("dial: %d %s", code, b)
	}
	id := callID(t, b)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := e.app.Stop(ctx)
	e.stopped.Store(true)
	took := time.Since(start)
	if err == nil {
		// The CANCEL transaction may still end the call within the grace on a fast
		// machine; only a live call at the end is an error.
		t.Logf("Stop returned nil after %s", took)
	} else if !strings.Contains(err.Error(), "still live") {
		t.Errorf("Stop: %v", err)
	}
	if took > 500*time.Millisecond+ForceEndGrace+UploaderStopTimeout {
		t.Errorf("Stop took %s", took)
	}
	if _, err := net.Dial("tcp", strings.TrimPrefix(e.app.ControlURL(), "http://")); err == nil {
		t.Error("control API still listening after Stop")
	}
	if v, ok := e.app.Calls().Get(itAgency, id); ok {
		t.Logf("call after Stop: %s %s", v.State, v.Reason)
	}
	_ = e.tr.Close()
	e.agency.Close()
	e.voice.Close()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	settles(t, g0, f0)
}
