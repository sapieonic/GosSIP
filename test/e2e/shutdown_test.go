package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestStopAfterLongAdminDrainEndsCalls: an operator drain with a long deadline, then a
// SIGTERM whose stop budget ends long before that deadline. The live calls must still be
// ended with system_shutdown (BYE after answer, CANCEL before), and their hangup callbacks
// delivered, before Stop returns.
func TestStopAfterLongAdminDrainEndsCalls(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{drainDeadline: time.Hour})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919890000001", answered(50*time.Millisecond, 0))
	tr.SetScript("+919890000002", simtrunk.RingForever())
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919890000001", "ld1"))
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), a.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	b := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919890000002", "ld2"))
	code, body, err := e.adminCtl.Do(context.Background(), http.MethodPost, "/v1/admin/drain", []byte(`{"deadline_s":3600}`), nil)
	if err != nil || code != http.StatusAccepted {
		t.Fatalf("drain: %v %d %s", err, code, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	e.stopped.Store(true)
	start := time.Now()
	err = e.app.Stop(ctx)
	t.Logf("Stop after %s: %v", time.Since(start), err)
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("Stop took %s", d)
	}

	// The callbacks were flushed before Stop returned.
	if got := e.agency.Events(a.Id); len(got) == 0 || got[len(got)-1].Event != "hangup" ||
		got[len(got)-1].Reason() != "system_shutdown" || got[len(got)-1].Status() != "completed" {
		t.Errorf("answered call events %v", e.agency.EventNames(a.Id))
	}
	if got := e.agency.Events(b.Id); len(got) == 0 || got[len(got)-1].Status() != "canceled" ||
		got[len(got)-1].Reason() != "system_shutdown" {
		t.Errorf("ringing call events %v", e.agency.EventNames(b.Id))
	}
	if _, err := waitCall(t, tr, "+919890000001").WaitMessage(ctxT(t, 2*time.Second), simtrunk.Received("BYE")); err != nil {
		t.Errorf("trunk got no BYE: %v", err)
	}
	if _, err := waitCall(t, tr, "+919890000002").WaitMessage(ctxT(t, 2*time.Second), simtrunk.Received("CANCEL")); err != nil {
		t.Errorf("trunk got no CANCEL: %v", err)
	}
}

// TestStopShortensLongAdminDrain: SIGTERM after an operator drain with a long deadline
// uses the configured GOSSIP_DRAIN_DEADLINE when it ends sooner.
func TestStopShortensLongAdminDrain(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{drainDeadline: time.Second})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	tr.SetScript("+919890000003", answered(50*time.Millisecond, 0))
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919890000003", "ld3"))
	if _, err := e.agency.WaitEvent(ctxT(t, 5*time.Second), a.Id, "answer"); err != nil {
		t.Fatal(err)
	}
	code, body, err := e.adminCtl.Do(context.Background(), http.MethodPost, "/v1/admin/drain", []byte(`{"deadline_s":3600}`), nil)
	if err != nil || code != http.StatusAccepted {
		t.Fatalf("drain: %v %d %s", err, code, body)
	}
	start := time.Now()
	e.stop()
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("Stop took %s; the configured drain deadline is 1s", d)
	}
	if got := e.agency.Events(a.Id); len(got) == 0 || got[len(got)-1].Event != "hangup" ||
		got[len(got)-1].Reason() != "system_shutdown" {
		t.Errorf("answered call events %v", e.agency.EventNames(a.Id))
	}
}
