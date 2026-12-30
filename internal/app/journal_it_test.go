package app

import (
	"encoding/json"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/callbacks"
	"github.com/sapieonic/gossip/internal/config"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/journal"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/testutil"
	"github.com/sapieonic/gossip/test/simtrunk"
)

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
	logs := &testutil.Buffer{}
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
	// The recovered edge also announces itself, once and only after the recovery: the hangup
	// and the edge-started event reach the consumer in either order. Edge A announced itself
	// before the crash.
	if _, err := a.agency.WaitEdgeStart(itCtx(t, 10*time.Second), bEdge.app.BootID()); err != nil {
		t.Fatal(err)
	}
	if got := bootIDs(a.agency); len(got) != 2 || got[0] != a.app.BootID() || got[1] != bEdge.app.BootID() {
		t.Errorf("edge-started boot ids %v, want one of A then one of B", got)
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

// TestDialogJournalRecoveryReappliesCallTimeRules (audit COV-1): the journal is not
// trusted beyond its shape. An entry that names a BYE destination no trunk could have (a
// documentation address here; link-local, private or the edge's own addresses alike) or a
// per-call callback URL outside the consumer's current allowed prefixes (narrowed across
// the crash, or written by someone else) is recovered without them: no BYE is sent and
// the source filter is not opened for that address, and the final hangup goes to the
// consumer's configured callback URL instead of the stored one.
func TestDialogJournalRecoveryReappliesCallTimeRules(t *testing.T) {
	t.Parallel()
	voice := itConsumer(t, itVoice) // its URL is not under agency's prefixes
	id := "call_" + core.NewULID()
	t0 := time.Now().Add(-time.Minute).UTC()
	e := journal.Entry{
		Version: 1, CallID: id, Consumer: itAgency, Direction: core.DirectionOutbound, TrunkID: "t1",
		To: "+919800000301", From: "+918000000000", SIPCallID: "sip-" + id, Codec: "pcma",
		CallbackURLs: callbacks.CallbackURLs{Hangup: voice.CallbackURL()},
		NextSequence: 1, CreatedAt: t0, RingingAt: t0.Add(time.Second), AnsweredAt: t0.Add(2 * time.Second),
		SavedAt: t0.Add(2 * time.Second),
		Dialog: dialog.Record{
			CallID: "sip-" + id, LocalTag: "lt", RemoteTag: "rt",
			LocalURI: "sip:+918000000000@127.0.0.1", RemoteURI: "sip:+919800000301@192.0.2.10",
			RemoteTarget: "sip:trunk@192.0.2.10:5060", CSeq: 1<<20 + 1, Transport: sip.UDP,
			Dest: netip.MustParseAddrPort("192.0.2.10:5060"),
		},
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	if err := os.MkdirAll(filepath.Join(spool, journal.SubDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, journal.SubDir, id+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &testutil.Buffer{}
	edge := newITEdge(t, itConfig{
		cfg: func(c *config.Config) {
			c.SpoolDir = spool
			c.DialogJournal = true
		},
		opts: func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(logs, nil)) },
	})
	h, err := edge.agency.WaitHangup(itCtx(t, 10*time.Second), id)
	if err != nil {
		t.Fatalf("no hangup at the consumer's configured callback URL: %v\n%s", err, logs.String())
	}
	if h.Fields["reason"] != "edge_restart" || h.Sequence != 1 {
		t.Fatalf("hangup %s", h.Body)
	}
	if len(voice.Events(id)) != 0 {
		t.Error("the hangup went to the stored URL outside agency's prefixes")
	}
	if !strings.Contains(logs.String(), `"bye_skipped":1`) {
		t.Errorf("BYE to a non-public journal destination was not skipped:\n%s", logs.String())
	}
	if got := journalFiles(t, spool); len(got) != 0 {
		t.Fatalf("journal after recovery: %v", got)
	}
}
