//go:build chaos

package e2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestChaosCrashRestart SIGKILLs an edge process mid-call (recordings being written,
// answer callbacks stuck behind a failing consumer endpoint) and starts a new process on
// the same SIP port, spool and durable outbox. It checks what survives and documents what
// does not:
//
//   - outbox: the pending answer callbacks are delivered by the new process with their
//     original event ids and sequences;
//   - spool: the half-written recordings are repaired, uploaded, and their recording
//     callbacks sent;
//   - orphaned trunk legs: the edge keeps no dialog state across a crash, so it can never
//     BYE them. A trunk that runs a session timer on us (we are the refresher) tears its
//     leg down when the refresh does not come; a trunk without session timers keeps its
//     leg up (here: forever; in production until the carrier's own media or max-duration
//     timer) and is billed meanwhile. Its BYE, when it comes, gets 481.
//   - no hangup callback is ever sent for a call that was live at the crash; the consumer
//     must reconcile those calls on the new boot id (docs/operations.md).
func TestChaosCrashRestart(t *testing.T) {
	t.Parallel()
	spec, agency := newChildSpec(t)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.7", DisableTCP: true})
	putTrunk := func(ctl *fakeconsumer.Control) {
		res, err := ctl.PutTrunk(context.Background(), "sim", trunkSpec(tr, "udp"))
		if err != nil || (res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK) {
			t.Fatalf("PUT trunk: %v %v", err, res)
		}
	}
	// Leg A: the trunk makes us the refresher with a 4 s session (it BYEs without a
	// refresh). Leg B: no session timer. Both recorded.
	timed := answered(50*time.Millisecond, 0)
	timed.SessionTimer = &simtrunk.SessionTimer{Expires: 4, Refresher: simtrunk.RefresherPeer}
	tr.SetScript("+919877000001", timed)
	tr.SetScript("+919877000002", answered(50*time.Millisecond, 0))

	e1 := startChild(t, spec)
	ctl1 := agency.Control(e1.ready.Control)
	putTrunk(ctl1)
	// Answer callbacks fail, so they sit in the outbox (retried) when the process dies.
	agency.FailCallbacks(fakeconsumer.FailurePlan{Event: "answer", Count: 1 << 30, Status: http.StatusServiceUnavailable})
	var ids []string
	for _, n := range []string{"+919877000001", "+919877000002"} {
		req := dialReq(agency, "sim", n, n)
		req.Record = ptr(true)
		ids = append(ids, mustDial(t, ctl1, req).Id)
	}
	legA, legB := waitCall(t, tr, "+919877000001"), waitCall(t, tr, "+919877000002")
	for _, n := range []string{"+919877000001", "+919877000002"} {
		s, err := agency.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
	}
	// Leg A is being refreshed by us before the crash.
	if _, err := legA.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Refreshes >= 1 }); err != nil {
		t.Fatalf("edge never refreshed leg A: %v", err)
	}
	var failedAnswers []string
	for _, id := range ids {
		for _, d := range agency.Deliveries(id) {
			if d.Event == "answer" && d.Status == http.StatusServiceUnavailable && !strings.Contains(strings.Join(failedAnswers, ","), d.EventID) {
				failedAnswers = append(failedAnswers, d.EventID)
			}
		}
	}
	if len(failedAnswers) != 2 {
		t.Fatalf("answer deliveries before the crash: %v", failedAnswers)
	}
	pendingBefore, _ := os.ReadDir(spec.OutboxDir)

	crashAt := time.Now()
	e1.kill(t)
	t.Logf("SIGKILLed the edge with 2 live recorded calls; outbox holds %d events", len(pendingBefore))
	tmp, _ := filepath.Glob(filepath.Join(spec.SpoolDir, "*.wav.tmp"))
	if len(tmp) != 2 {
		t.Errorf("spool after the crash: %d half-written recordings, want 2", len(tmp))
	}
	agency.ClearCallbackFailures()

	e2 := startChild(t, spec)
	if e2.ready.Boot == e1.ready.Boot {
		t.Fatal("same boot id after restart")
	}
	ctl2 := agency.Control(e2.ready.Control)

	// Outbox restore: each answer arrives with its original event id.
	for i, id := range ids {
		ev, err := agency.WaitEvent(ctxT(t, 20*time.Second), id, "answer")
		if err != nil {
			t.Fatalf("pending answer of %s not restored: %v", id, err)
		}
		if !strings.Contains(strings.Join(failedAnswers, ","), ev.EventID) || ev.Sequence != 2 {
			t.Errorf("call %d: restored answer %s seq %d, not one of the original %v", i, ev.EventID, ev.Sequence, failedAnswers)
		}
	}
	// Spool recovery: both recordings are repaired and uploaded, and announced.
	for _, id := range ids {
		rec, err := agency.WaitEvent(ctxT(t, 30*time.Second), id, "recording")
		if err != nil {
			t.Fatalf("no recording callback for %s after restart: %v", id, err)
		}
		var body struct {
			Recording struct {
				Status     string `json:"status"`
				DurationMS int64  `json:"duration_ms"`
				Key        string `json:"key"`
			} `json:"recording"`
		}
		_ = rec.Decode(&body)
		if body.Recording.Status != "uploaded" || body.Recording.DurationMS < 1000 {
			t.Errorf("recording of %s after the crash: %s", id, rec.Body)
		}
		if _, err := os.Stat(filepath.Join(spec.StoreDir, agencyID+"-recordings", filepath.FromSlash(body.Recording.Key))); err != nil {
			t.Errorf("object not stored: %v", err)
		}
		if n := endings(agency, id); n != 0 {
			t.Errorf("call %s: %d endings after a crash (the edge has no state to send one)", id, n)
		}
	}
	eventually(t, 10*time.Second, "outbox drained", func() bool {
		ents, _ := os.ReadDir(spec.OutboxDir)
		return len(ents) == 0
	})

	// Orphaned trunk legs. A: the trunk's session timer ends it: it sends BYE once the
	// refresh is overdue (the BYE itself goes unanswered while the new process does not
	// know the trunk yet: unknown sources are dropped silently).
	if m, err := legA.WaitMessage(ctxT(t, 15*time.Second), simtrunk.Sent("BYE")); err != nil {
		t.Errorf("leg A (session timer, edge refresher) not torn down %v after the crash", time.Since(crashAt))
	} else {
		t.Logf("leg A torn down by the trunk's session timer %v after the crash", m.Time.Sub(crashAt).Round(time.Millisecond))
	}
	// B: nothing ends it. It is still up well after the crash.
	time.Sleep(5 * time.Second)
	if legB.State().Ended {
		t.Errorf("leg B ended without anyone ending it: %+v", legB.State())
	} else {
		t.Logf("leg B (no session timer) still up %v after the crash: orphaned at the carrier", time.Since(crashAt).Round(time.Second))
	}
	// The consumer re-pushes its trunks on the new boot id; then the orphan's BYE gets a
	// clean 481 (before that it would be dropped as from an unknown source).
	putTrunk(ctl2)
	if err := legB.Bye(ctxT(t, 10*time.Second), 16); err != nil {
		t.Logf("orphan BYE: %v", err)
	}
	if st := legB.State(); st.ByeStatus != http.StatusOK && st.ByeStatus != 481 {
		t.Errorf("orphan BYE answered %d, want 481", st.ByeStatus)
	}
	t.Logf("orphan BYE answered %d", legB.State().ByeStatus)

	// The restarted edge serves new calls.
	tr.SetScript("+919877000003", answered(50*time.Millisecond, 500*time.Millisecond))
	c := mustDial(t, ctl2, dialReq(agency, "sim", "+919877000003", "after-crash"))
	if ev := requireOneEnding(t, agency, c.Id, 20*time.Second); ev.Status() != "completed" {
		t.Errorf("call after restart: %s", ev.Body)
	}
	for _, v := range agency.TakeViolations() {
		t.Logf("consumer-side violation (expected after a crash: %s)", v)
	}
	for _, r := range agency.TakeRejections() {
		t.Errorf("signature rejection: %s", r)
	}
}

// kill sends SIGKILL and waits for the process to go.
func (c *childEdge) kill(t *testing.T) {
	t.Helper()
	if err := c.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-time.After(10 * time.Second):
		t.Fatal("child did not die")
	}
}
