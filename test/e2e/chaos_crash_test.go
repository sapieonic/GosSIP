//go:build chaos

package e2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestChaosCrashRestart SIGKILLs an edge process mid-call (two answered, recorded calls)
// and starts a new process on the same SIP port and spool, with cmd/gossip's defaults:
// the crash-recovery journal on and no durable callback outbox (ADR 0030, ADR 0028). It
// checks what the next start does with the calls the crash cut:
//
//   - journal: before serving, the new process BYEs each orphaned trunk leg with Q.850 41
//     edge_restart (leg A has a session timer with us as refresher, leg B none: neither
//     waits for the carrier's timers), and the consumer gets one hangup per call, completed
//     / edge_restart / system, answered, recording_pending, with the sequence after the
//     answer;
//   - spool: the half-written recordings are repaired, uploaded, and their recording
//     callbacks sent after the hangup;
//   - the journal is empty afterwards, and the restarted edge serves new calls.
//
// Callbacks still queued at the crash are lost with NopStore; TestChaosCrashRestartOutbox
// covers an injected durable outbox.
func TestChaosCrashRestart(t *testing.T) {
	t.Parallel()
	spec, agency := newChildSpec(t)
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.7", DisableTCP: true})
	// Leg A: the trunk makes us the refresher with an 8 s session (it BYEs without a
	// refresh). Leg B: no session timer. Both recorded.
	timed := answered(50*time.Millisecond, 0)
	timed.SessionTimer = &simtrunk.SessionTimer{Expires: 8, Refresher: simtrunk.RefresherPeer}
	tr.SetScript("+919877000001", timed)
	tr.SetScript("+919877000002", answered(50*time.Millisecond, 0))

	e1 := startChild(t, spec)
	putChildTrunk(t, agency.Control(e1.ready.Control), tr)
	ids := dialRecorded(t, agency, agency.Control(e1.ready.Control), "+919877000001", "+919877000002")
	legA, legB := waitCall(t, tr, "+919877000001"), waitCall(t, tr, "+919877000002")
	for _, id := range ids {
		if _, err := agency.WaitEvent(ctxT(t, 10*time.Second), id, "answer"); err != nil {
			t.Fatal(err)
		}
	}
	// Leg A is being refreshed by us before the crash.
	if _, err := legA.WaitState(ctxT(t, 10*time.Second), func(s simtrunk.CallState) bool { return s.Refreshes >= 1 }); err != nil {
		t.Fatalf("edge never refreshed leg A: %v", err)
	}
	eventually(t, 5*time.Second, "both calls journaled", func() bool { return len(journalEntries(t, spec)) == 2 })

	crashAt := time.Now()
	e1.kill(t)
	t.Logf("SIGKILLed the edge with 2 live recorded calls")
	tmp, _ := filepath.Glob(filepath.Join(spec.SpoolDir, "*.wav.tmp"))
	if len(tmp) != 2 {
		t.Errorf("spool after the crash: %d half-written recordings, want 2", len(tmp))
	}
	if legA.State().Ended || legB.State().Ended {
		t.Fatal("a leg ended before the restart")
	}

	e2 := startChild(t, spec)
	if e2.ready.Boot == e1.ready.Boot {
		t.Fatal("same boot id after restart")
	}
	// Start returned: the recovery ran. Both legs got our BYE, not the carrier's timers.
	for name, leg := range map[string]*simtrunk.Call{"A": legA, "B": legB} {
		st, err := leg.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.Ended })
		if err != nil {
			t.Fatalf("leg %s still up %v after the crash: orphaned at the carrier", name, time.Since(crashAt).Round(time.Millisecond))
		}
		if st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=41") || !strings.Contains(st.EndReason, "edge_restart") {
			t.Errorf("leg %s ended by %s with %q, want our BYE with Q.850 41 edge_restart", name, st.EndedBy, st.EndReason)
		}
	}
	t.Logf("orphaned legs BYEd by the restarted edge %v after the crash", time.Since(crashAt).Round(time.Millisecond))
	for _, id := range ids {
		h := requireOneEnding(t, agency, id, 10*time.Second)
		if h.Event != "hangup" || h.Status() != "completed" || h.Reason() != "edge_restart" || h.String("ended_by") != "system" ||
			h.Fields["answered"] != true || h.Fields["recording_pending"] != true || h.Sequence != 3 {
			t.Errorf("hangup of %s after the crash: seq %d %s", id, h.Sequence, h.Body)
		}
		// Spool recovery: the recording is repaired, uploaded and announced after the hangup.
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
		if body.Recording.Status != "uploaded" || body.Recording.DurationMS < 1000 || rec.Sequence != h.Sequence+1 {
			t.Errorf("recording of %s after the crash: seq %d %s", id, rec.Sequence, rec.Body)
		}
		if _, err := os.Stat(filepath.Join(spec.StoreDir, agencyID+"-recordings", filepath.FromSlash(body.Recording.Key))); err != nil {
			t.Errorf("object not stored: %v", err)
		}
	}
	if got := journalEntries(t, spec); len(got) != 0 {
		t.Errorf("journal after recovery: %v", got)
	}

	// The consumer re-pushes its trunks on the new boot id; the restarted edge serves new
	// calls.
	ctl2 := agency.Control(e2.ready.Control)
	putChildTrunk(t, ctl2, tr)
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

// TestChaosCrashRestartOutbox is the crash test with an injected durable callback outbox
// (ADR 0028), which cmd/gossip does not ship: answer callbacks stuck behind a failing
// consumer endpoint at the crash are delivered by the new process with their original
// event ids and sequences, before the journal's edge_restart hangup that follows them.
func TestChaosCrashRestartOutbox(t *testing.T) {
	t.Parallel()
	spec, agency := newChildSpec(t)
	spec.DurableOutbox = true
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.8", DisableTCP: true})
	tr.SetScript("+919877000011", answered(50*time.Millisecond, 0))
	tr.SetScript("+919877000012", answered(50*time.Millisecond, 0))

	e1 := startChild(t, spec)
	putChildTrunk(t, agency.Control(e1.ready.Control), tr)
	// Answer callbacks fail, so they sit in the outbox (retried) when the process dies.
	agency.FailCallbacks(fakeconsumer.FailurePlan{Event: "answer", Count: 1 << 30, Status: http.StatusServiceUnavailable})
	ids := dialRecorded(t, agency, agency.Control(e1.ready.Control), "+919877000011", "+919877000012")
	var failedAnswers []string
	eventually(t, 10*time.Second, "answer deliveries failing", func() bool {
		failedAnswers = failedAnswers[:0]
		for _, id := range ids {
			for _, d := range agency.Deliveries(id) {
				if d.Event == "answer" && d.Status == http.StatusServiceUnavailable && !slices.Contains(failedAnswers, d.EventID) {
					failedAnswers = append(failedAnswers, d.EventID)
				}
			}
		}
		return len(failedAnswers) == 2
	})
	eventually(t, 5*time.Second, "both calls journaled", func() bool { return len(journalEntries(t, spec)) == 2 })
	e1.kill(t)
	agency.ClearCallbackFailures()

	startChild(t, spec)
	for i, id := range ids {
		ev, err := agency.WaitEvent(ctxT(t, 20*time.Second), id, "answer")
		if err != nil {
			t.Fatalf("pending answer of %s not restored: %v", id, err)
		}
		if !slices.Contains(failedAnswers, ev.EventID) || ev.Sequence != 2 {
			t.Errorf("call %d: restored answer %s seq %d, not one of the original %v", i, ev.EventID, ev.Sequence, failedAnswers)
		}
		if h := requireOneEnding(t, agency, id, 10*time.Second); h.Reason() != "edge_restart" || h.Sequence != 3 {
			t.Errorf("hangup of %s: seq %d %s", id, h.Sequence, h.Body)
		}
	}
	eventually(t, 10*time.Second, "outbox drained", func() bool {
		ents, _ := os.ReadDir(spec.OutboxDir)
		return len(ents) == 0
	})
}

// putChildTrunk pushes the simulated trunk as "sim".
func putChildTrunk(t *testing.T, ctl *fakeconsumer.Control, tr *simtrunk.Trunk) {
	t.Helper()
	res, err := ctl.PutTrunk(context.Background(), "sim", trunkSpec(tr, "udp"))
	if err != nil || (res.StatusCode() != http.StatusCreated && res.StatusCode() != http.StatusOK) {
		t.Fatalf("PUT trunk: %v %v", err, res)
	}
}

// dialRecorded dials recorded calls to numbers and waits until each one's media flows.
func dialRecorded(t *testing.T, fc *fakeconsumer.Consumer, ctl *fakeconsumer.Control, numbers ...string) []string {
	t.Helper()
	var ids []string
	for _, n := range numbers {
		req := dialReq(fc, "sim", n, n)
		req.Record = ptr(true)
		ids = append(ids, mustDial(t, ctl, req).Id)
	}
	for _, n := range numbers {
		s, err := fc.WaitStream(ctxT(t, 10*time.Second), n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WaitFrame(ctxT(t, 5*time.Second), fakeconsumer.IsEvent("media")); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// journalEntries lists the child's crash-recovery journal entries.
func journalEntries(t *testing.T, spec childSpec) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(spec.SpoolDir, journal.SubDir, "call_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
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
