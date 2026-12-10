package e2e

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestReconnectToStalledConsumerBoundedByWindow: the media socket drops and the consumer
// then accepts the edge's reconnect but never reads the new socket (a stalled reader: no
// pong, no frame). An accepted upgrade is not a working socket, so the call ends
// stream_lost when the reconnect window passes, not one ping timeout per reconnect later
// (5 reconnects × 15 s before ADR 0027 was amended).
func TestReconnectToStalledConsumerBoundedByWindow(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{}) // reconnect window 1.5 s
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.62", DisableTCP: true})
	tr.SetDefaultScript(simtrunk.Answer(0))
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))

	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919837000001", "stall"))
	first, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "stall")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("start")); err != nil {
		t.Fatal(err)
	}
	e.agency.SetStreamBehaviour("stall", fakeconsumer.StreamBehaviour{NeverRead: true})
	dropped := time.Now()
	first.CloseAbruptly()
	if _, err := e.agency.WaitStreamN(ctxT(t, 10*time.Second), "stall", 1); err != nil {
		t.Fatalf("no reconnect: %v", err)
	}
	hangup(t, e.agency, c.Id, "completed", "stream_lost", "system")
	window := e.cfg.StreamReconnectWindow
	// The edge's pong timeout is 10 s: ending well before it shows the window bounded the
	// outage, not a ping timeout.
	if d := time.Since(dropped); d < window || d > window+5*time.Second {
		t.Errorf("ended %v after the drop, want about the %v window", d, window)
	}
	m := e.metrics(t)
	if v := metricValue(m, "sip_media_ws_reconnects_total", `consumer="agency"`, `result="failed"`); v != 1 {
		t.Errorf("sip_media_ws_reconnects_total{result=failed} = %v, want 1", v)
	}
	if v := metricValue(m, "sip_media_ws_reconnects_total", `consumer="agency"`, `result="ok"`); v > 0 {
		t.Errorf("sip_media_ws_reconnects_total{result=ok} = %v, want 0", v)
	}
}
