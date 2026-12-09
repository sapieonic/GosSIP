package app

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/test/simtrunk"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// journalFiles lists the entries in a spool's journal.
func journalFiles(t *testing.T, spool string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(spool, journal.SubDir, "call_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestDialogJournalRecovery wires the journal through the whole edge. Edge A answers a
// call and journals it; A then "dies" for the consumer (its dispatcher closed, so nothing
// more reaches it) while the trunk leg stays up. Edge B starts on a spool holding A's
// journal entry, as a restart after a crash would: before serving traffic it sends BYE
// with Q.850 41 edge_restart to the trunk (whose 200 passes the source filter although no
// trunk is configured yet), the consumer gets one hangup completed/edge_restart with the
// next sequence, GET shows the call ended, and the journal is empty. A call ended
// normally on A leaves no entry.
func TestDialogJournalRecovery(t *testing.T) {
	t.Parallel()
	a := newITEdge(t, itConfig{cfg: func(c *config.Config) { c.DialogJournal = true }})
	a.putTrunk(a.agencyCtl, "t1", a.trunkSpec())
	a.tr.SetScript("+919800000301", simtrunk.Answer(30*time.Millisecond))
	a.tr.SetScript("+919800000302", simtrunk.Answer(30*time.Millisecond))

	// A normal call: journaled while answered, gone once it ends.
	code, _, b := raw(t, a.agencyCtl, "POST", "/v1/calls", itDialReq(a.agency, "t1", "+919800000302", "n"), nil)
	if code != 201 {
		t.Fatalf("dial: %d %s", code, b)
	}
	normal := callID(t, b)
	if _, err := a.agency.WaitEvent(itCtx(t, 10*time.Second), normal, "answer"); err != nil {
		t.Fatal(err)
	}
	itEventually(t, 5*time.Second, "journal entry", func() bool { return len(journalFiles(t, a.cfg.SpoolDir)) == 1 })
	raw(t, a.agencyCtl, "DELETE", "/v1/calls/"+normal, nil, nil)
	if _, err := a.agency.WaitHangup(itCtx(t, 10*time.Second), normal); err != nil {
		t.Fatal(err)
	}
	itEventually(t, 5*time.Second, "entry removed", func() bool { return len(journalFiles(t, a.cfg.SpoolDir)) == 0 })

	// The call the crash cuts.
	code, _, b = raw(t, a.agencyCtl, "POST", "/v1/calls", itDialReq(a.agency, "t1", "+919800000301", "c"), nil)
	if code != 201 {
		t.Fatalf("dial: %d %s", code, b)
	}
	id := callID(t, b)
	if _, err := a.agency.WaitEvent(itCtx(t, 10*time.Second), id, "answer"); err != nil {
		t.Fatal(err)
	}
	itEventually(t, 5*time.Second, "journal entry", func() bool { return len(journalFiles(t, a.cfg.SpoolDir)) == 1 })
	files := journalFiles(t, a.cfg.SpoolDir)
	entry, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(files[0]); fi.Mode().Perm() != 0o600 {
		t.Errorf("entry mode %v", fi.Mode())
	}
	sc, err := a.tr.WaitCall(itCtx(t, 5*time.Second), func(c *simtrunk.Call) bool { return c.State().To == "+919800000301" })
	if err != nil {
		t.Fatal(err)
	}
	_ = a.app.callbacks.Close(itCtx(t, time.Millisecond)) // A is "dead" for the consumer

	spoolB := t.TempDir()
	if err := os.MkdirAll(filepath.Join(spoolB, journal.SubDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spoolB, journal.SubDir, filepath.Base(files[0])), entry, 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	bEdge := newITEdge(t, itConfig{
		cfg: func(c *config.Config) {
			c.SpoolDir = spoolB
			c.DialogJournal = true
			c.Consumers = a.cfg.Consumers // the same consumer services
		},
		opts: func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) },
	})

	// Start returned: the recovery is done.
	st, err := sc.WaitState(itCtx(t, 5*time.Second), func(s simtrunk.CallState) bool { return s.Ended })
	if err != nil {
		t.Fatal(err)
	}
	if st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=41") || !strings.Contains(st.EndReason, "edge_restart") {
		t.Fatalf("trunk leg ended by %s with %q", st.EndedBy, st.EndReason)
	}
	h, err := a.agency.WaitHangup(itCtx(t, 10*time.Second), id)
	if err != nil {
		t.Fatal(err)
	}
	if h.Fields["reason"] != "edge_restart" || h.Fields["status"] != "completed" || h.Fields["ended_by"] != "system" ||
		h.Fields["answered"] != true || h.Sequence != 3 || h.Fields["recording_pending"] != false {
		t.Fatalf("hangup %s", h.Body)
	}
	if !strings.Contains(logs.String(), `"bye_ok":1`) {
		t.Errorf("recovery report missing or BYE not answered (source filter?):\n%s", logs.String())
	}
	if got := journalFiles(t, spoolB); len(got) != 0 {
		t.Fatalf("journal after recovery: %v", got)
	}
	v, ok := bEdge.app.Calls().Get(core.ConsumerID(itAgency), id)
	if !ok || v.Reason != core.ReasonEdgeRestart || !v.Ended() {
		t.Fatalf("GET view %+v", v)
	}
	if code, _, b := raw(t, a.agency.Control(bEdge.app.ControlURL()), "GET", "/v1/calls/"+id, nil, nil); code != 200 ||
		!strings.Contains(string(b), `"edge_restart"`) {
		t.Fatalf("GET on B: %d %s", code, b)
	}
}
