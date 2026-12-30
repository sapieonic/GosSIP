//go:build smoke

package smoke

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/test/fakeconsumer"
	"github.com/sapieonic/gossip/test/simtrunk"
)

// TestSIGKILLAndRestart is the crash-recovery chaos test (ADR 0030). Two answered calls
// are live, one recorded and one with RFC 4028 session timers that the trunk refreshes,
// when the edge gets SIGKILL: no BYE leaves, no hangup is sent. A new process on the same
// configuration and spool:
//
//   - sends the trunk a BYE for both legs with Reason Q.850;cause=41;text="edge_restart"
//     within a few seconds of starting, from its journal, before any trunk is pushed;
//   - sends the consumer exactly one hangup per call, completed/edge_restart/system,
//     recording_pending only for the recorded one, with the next sequence (the fake
//     consumer rejects gaps and repeats);
//   - repairs the half-written recording and, once the upload is given up (no S3 here,
//     GOSSIP_RECORDING_MAX_SPOOL_AGE is short), sends its recording callback after the
//     hangup, with the sequence after it;
//   - answers GET /v1/calls/{id} with the recovered outcome, reports a new boot id with
//     an empty trunk table, and leaves the journal empty;
//   - tells each consumer once, with an edge-started callback, as the first process did.
func TestSIGKILLAndRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p1, ready1 := startEdge(t, e)
	tr := newTrunk(t)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	const recNum, timerNum = "+919812300031", "+919812300032"
	tr.SetScript(recNum, answered(0))
	timed := answered(0)
	timed.SessionTimer = &simtrunk.SessionTimer{Expires: 90, Refresher: simtrunk.RefresherTrunk, Method: sip.UPDATE,
		RefreshEvery: 200 * time.Millisecond}
	tr.SetScript(timerNum, timed)

	rec := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
		To: recNum, From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("rec"), Record: ptr(true),
	})
	tim := mustDial(t, e.agencyCtl(), api.CallCreateRequest{
		To: timerNum, From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("timer"),
	})
	s, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "rec")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PlayAudio(ctxT(t, 5*time.Second), 400, 160, 0x55); err != nil {
		t.Fatal(err)
	}
	if _, err := e.agency.WaitStream(ctxT(t, 10*time.Second), "timer"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "a recording being written", func() bool {
		return containsAll(spoolFiles(t, e.spool, rec.Id), rec.Id+".wav.tmp")
	})
	recLeg, timLeg := waitTrunkCall(t, tr, recNum), waitTrunkCall(t, tr, timerNum)
	if _, err := timLeg.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool {
		ok := 0
		for _, r := range s.InDialog {
			if r.Method == sip.UPDATE && r.Status == 200 {
				ok++
			}
		}
		return ok >= 2
	}); err != nil {
		t.Fatalf("no session refresh before the crash: %v", err)
	}
	journalDir := filepath.Join(e.spool, "journal")
	eventually(t, 5*time.Second, "both calls journaled", func() bool {
		return len(journalEntries(t, journalDir)) == 2
	})
	for _, f := range journalEntries(t, journalDir) {
		if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("journal entry %s: %v %v", f, fi.Mode(), err)
		}
		b, _ := os.ReadFile(f)
		for _, sec := range e.secrets() {
			if sec != "" && strings.Contains(string(b), sec) {
				t.Errorf("journal entry %s holds a secret", f)
			}
		}
	}

	p1.signal(syscall.SIGKILL)
	if code := p1.wait(10 * time.Second); code != -1 {
		t.Errorf("exit code after SIGKILL %d", code)
	}
	for _, id := range []string{rec.Id, tim.Id} {
		if names := e.agency.EventNames(id); len(names) == 0 || names[len(names)-1] != "answer" {
			t.Errorf("%s: events before the restart %v, want ending with answer", id, names)
		}
	}
	for _, leg := range []*simtrunk.Call{recLeg, timLeg} {
		if st := leg.State(); st.Ended {
			t.Fatalf("trunk leg %s ended before the restart: %+v", leg.ID, st)
		}
	}

	// Restart on the same configuration and spool; the recording is given up quickly.
	e.vars["GOSSIP_RECORDING_MAX_SPOOL_AGE"] = "5s"
	restart := time.Now()
	p2, ready2 := startEdge(t, e)
	for _, leg := range []*simtrunk.Call{recLeg, timLeg} {
		st, err := leg.WaitState(ctxT(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.Ended })
		if err != nil {
			t.Fatalf("trunk leg %s not ended after the restart: %v", leg.ID, err)
		}
		if st.EndedBy != "peer" || st.EndReason != `Q.850;cause=41;text="edge_restart"` {
			t.Errorf("trunk leg %s ended by %s with %q", leg.ID, st.EndedBy, st.EndReason)
		}
		if d := st.EndedAt.Sub(restart); d > 5*time.Second {
			t.Errorf("trunk leg %s ended %v after the restart", leg.ID, d)
		}
	}
	rep := p2.waitLog(10*time.Second, "recovery report", func(l logLine) bool { return l.Msg() == "recovered calls of the previous run" })
	if rep["calls"] != 2.0 || rep["bye_ok"] != 2.0 || rep["recordings_pending"] != 1.0 {
		t.Errorf("recovery report %v", rep)
	}

	h1 := hangup(t, e.agency, rec.Id, "completed", "edge_restart", "system")
	h2 := hangup(t, e.agency, tim.Id, "completed", "edge_restart", "system")
	if p, _ := h1.Fields["recording_pending"].(bool); !p {
		t.Errorf("recorded call: recording_pending false: %s", h1.Body)
	}
	if p, _ := h2.Fields["recording_pending"].(bool); p {
		t.Errorf("unrecorded call: recording_pending true: %s", h2.Body)
	}
	for _, h := range []struct {
		id string
		n  int
	}{{rec.Id, h1.Sequence}, {tim.Id, h2.Sequence}} {
		if want := len(e.agency.Events(h.id)); h.n != want {
			t.Errorf("%s: hangup sequence %d, want %d (after the earlier events)", h.id, h.n, want)
		}
	}
	recEv, err := e.agency.WaitEvent(ctxT(t, 30*time.Second), rec.Id, "recording")
	if err != nil {
		t.Fatalf("no recording callback: %v; events %v", err, e.agency.EventNames(rec.Id))
	}
	if recEv.Sequence != h1.Sequence+1 {
		t.Errorf("recording sequence %d after hangup %d", recEv.Sequence, h1.Sequence)
	}
	if names := e.agency.EventNames(rec.Id); names[len(names)-2] != "hangup" || names[len(names)-1] != "recording" {
		t.Errorf("recorded call events %v", names)
	}
	for _, id := range []string{rec.Id, tim.Id} {
		n := 0
		for _, name := range e.agency.EventNames(id) {
			if name == "hangup" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d hangups", id, n)
		}
		code, c := getCall(t, e.agencyCtl(), id)
		if code != http.StatusOK || c.Reason == nil || string(*c.Reason) != "edge_restart" || c.Answered != true {
			t.Errorf("GET %s after restart: %d %+v", id, code, c)
		}
	}
	if got := journalEntries(t, journalDir); len(got) != 0 {
		t.Errorf("journal after recovery: %v", got)
	}

	// What the old crash test checked still holds.
	if ready2.Str("boot_id") == ready1.Str("boot_id") || !strings.HasPrefix(ready2.Str("boot_id"), "boot_") {
		t.Errorf("boot ids %s then %s", ready1.Str("boot_id"), ready2.Str("boot_id"))
	}
	p2.waitLog(10*time.Second, "spool repair", func(l logLine) bool {
		return l.Msg() == "recording spool: repaired recording whose call never closed" && l.Str("call_id") == rec.Id
	})
	resumed := p2.waitLog(10*time.Second, "spool resume", func(l logLine) bool {
		return l.Msg() == "recording spool: resuming uploads"
	})
	if n, _ := resumed["items"].(float64); n != 1 {
		t.Errorf("resumed %v items", resumed["items"])
	}
	for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
		if _, err := fc.WaitEdgeStart(ctxT(t, 10*time.Second), ready2.Str("boot_id")); err != nil {
			t.Errorf("%s: no edge-started of the second process: %v", fc.ID(), err)
		}
		evs := fc.EdgeStarts()
		if len(evs) != 2 || evs[0].BootID() != ready1.Str("boot_id") || evs[1].BootID() != ready2.Str("boot_id") {
			t.Errorf("%s: edge-started events %v, want one per process", fc.ID(), evs)
		}
	}
	_, hdr, hl := health(t, e, e.agency.Token())
	if hl.BootId != ready2.Str("boot_id") || hdr.Get("X-Gossip-Boot-Id") != hl.BootId || hl.Trunks == nil || len(*hl.Trunks) != 0 {
		t.Errorf("health after restart %v %+v", hdr, hl)
	}
	p2.signal(sigterm)
	if code := p2.wait(30 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
	p2.checkNoSecrets(e.secrets())
}

func journalEntries(t testing.TB, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "call_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRepeatedDialAfterRestart: the edge dies while a dial of the consumer is unanswered as
// far as the consumer knows. It repeats the request with the same key to the new process,
// which has lost its keys. With the boot id the request was first meant for
// (X-Gossip-Expected-Boot-Id, ADR 0046) nothing is dialled and the callee's phone does not
// ring a second time.
func TestRepeatedDialAfterRestart(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p1, ready1 := startEdge(t, e)
	tr := newTrunk(t)
	const number, key = "+919812300041", "lead-41-attempt-1"
	tr.SetScript(number, answered(0))
	req := api.CallCreateRequest{To: number, From: fromNum, TrunkId: "carrier", StreamUrl: e.agency.StreamURL("again")}
	dial := func(key, boot string) *api.CreateCallResponse {
		t.Helper()
		res, err := e.agencyCtl().CreateCallWithResponse(ctxT(t, 20*time.Second),
			&api.CreateCallParams{IdempotencyKey: &key, XGossipExpectedBootId: &boot}, req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	invited := func() int {
		n := 0
		for _, c := range tr.Calls() {
			if c.State().To == number {
				n++
			}
		}
		return n
	}

	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	boot1 := ready1.Str("boot_id")
	first := dial(key, boot1)
	if first.JSON201 == nil {
		t.Fatalf("first dial: %d %s", first.StatusCode(), first.Body)
	}
	p1.signal(syscall.SIGKILL)
	p1.wait(10 * time.Second)

	_, ready2 := startEdge(t, e)
	putTrunk(t, e.agencyCtl(), "carrier", trunkSpec(tr, false))
	again := dial(key, boot1)
	if again.JSON409 == nil || again.JSON409.Error.Details["reason"] != "boot_id_mismatch" {
		t.Fatalf("repeat with the old boot id: %d %s", again.StatusCode(), again.Body)
	}
	// The refusal is for the boot id alone and used nothing up: a new decision to call dials,
	// even with the same key. It also gives a wrong second INVITE time to show up.
	if res := dial(key, ready2.Str("boot_id")); res.JSON201 == nil || res.HTTPResponse.Header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("dial with the current boot id: %d %s", res.StatusCode(), res.Body)
	}
	if n := invited(); n != 2 {
		t.Errorf("the trunk got %d calls to %s, want the first and the deliberate one", n, number)
	}
}

// TestCrashLoopEdgeStarted: the edge is killed twice right after starting, while agency's
// callback endpoint is down. A killed process never comes back through a later one: once
// agency's endpoint is up again it gets the living process's boot id only, and voice-core,
// which was up all along, got one event per process.
func TestCrashLoopEdgeStarted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.agency.SetCallbackOutage(http.StatusServiceUnavailable)
	var boots []string
	for i := range 2 {
		p, ready := startEdge(t, e)
		boots = append(boots, ready.Str("boot_id"))
		for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
			if _, err := fc.WaitEdgeStartDeliveries(ctxT(t, 10*time.Second), i+1); err != nil {
				t.Fatalf("process %d, %s: %v", i+1, fc.ID(), err)
			}
		}
		if _, err := e.voice.WaitEdgeStart(ctxT(t, 10*time.Second), ready.Str("boot_id")); err != nil {
			t.Fatal(err)
		}
		p.signal(syscall.SIGKILL)
		p.wait(10 * time.Second)
	}
	e.agency.EndCallbackOutage()
	p, ready := startEdge(t, e)
	boots = append(boots, ready.Str("boot_id"))
	for _, fc := range []*fakeconsumer.Consumer{e.agency, e.voice} {
		if _, err := fc.WaitEdgeStart(ctxT(t, 10*time.Second), ready.Str("boot_id")); err != nil {
			t.Fatalf("%s: %v", fc.ID(), err)
		}
	}
	p.signal(sigterm)
	if code := p.wait(30 * time.Second); code != 0 {
		t.Errorf("exit code %d", code)
	}
	ids := func(fc *fakeconsumer.Consumer) (out []string) {
		for _, ev := range fc.EdgeStarts() {
			out = append(out, ev.BootID())
		}
		return out
	}
	if got := ids(e.voice); !slices.Equal(got, boots) {
		t.Errorf("voice-core boot ids %v, want %v", got, boots)
	}
	if got := ids(e.agency); !slices.Equal(got, boots[2:]) {
		t.Errorf("agency boot ids %v, want only %v", got, boots[2:])
	}
}
