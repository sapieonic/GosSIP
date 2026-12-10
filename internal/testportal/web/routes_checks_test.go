package web

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	capi "github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/store"
)

func TestChecksPage(t *testing.T) {
	d := fakeDeps()
	d.Cfg.CheckNumbers = map[string]string{"busy": "+919990000002", "from": "+919990009999"}
	_ = d.Store.PutDesiredTrunk(model.DesiredTrunk{ID: "sim-1"})
	w := do(t, newTestServer(t, d), http.MethodGet, "/checks", nil)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("GET /checks = %d", w.Code)
	}
	for _, c := range checks.Catalogue() {
		if !strings.Contains(body, `data-check-id="`+c.ID+`"`) || !strings.Contains(body, `action="/checks/`+c.ID+`/run"`) {
			t.Errorf("check %s missing", c.ID)
		}
	}
	for _, want := range []string{Banner, `value="&#43;919990000002"`, `name="from" value="&#43;919990009999"`,
		`<option value="sim-1" selected>`, `href="/checks/export.md"`, "Arm the DID", `<option value="486" selected>`} {
		if !strings.Contains(body, want) {
			t.Errorf("checks page lacks %s", want)
		}
	}
}

func TestCheckRunDialsAndLinks(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01CHECK")
	s := newTestServer(t, d)
	w := postForm(t, s, "/checks/no_answer/run", url.Values{"number": {"+919990000003"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/calls/call_01CHECK" {
		t.Fatalf("run = %d %s\n%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	req := rec.reqs[0]
	if req.To != "+919990000003" || *req.RingTimeoutS != 60 || *req.ClientRef != "tp-check-no_answer" {
		t.Fatalf("request = %+v", req)
	}
	runs := d.Checks.Runs()
	if len(runs) != 1 || runs[0].CallID != "call_01CHECK" || runs[0].CheckID != "no_answer" || runs[0].Tester != "tester" {
		t.Fatalf("runs = %+v", runs)
	}
	if c, _, _ := d.Store.Call("call_01CHECK"); c.CheckRunID != runs[0].ID {
		t.Fatalf("call not linked: %+v", c)
	}
	// The hangup arrives; the page shows the comparison.
	d.Store.UpdateCall("call_01CHECK", func(c *model.CallView) {
		r := "ring_timeout"
		c.Final = &model.Final{Status: "no_answer", Reason: &r, EndedBy: "system"}
	})
	body := do(t, s, http.MethodGet, "/checks", nil).Body.String()
	if !strings.Contains(body, `data-auto="match"`) || !strings.Contains(body, "no_answer / ring_timeout / null / null / system / false") {
		t.Fatalf("run not evaluated:\n%s", body)
	}
	if acts := d.Audit.(*auth.FakeAuditor).Actions(); !slices.Equal(acts, []string{"call.dial", "check.run"}) {
		t.Fatalf("audit = %v", acts)
	}
	// The run reaches the store's JSONL sink through the seam (no type assertion).
	recs := d.Store.(*model.FakeStore).Records()
	if len(recs) == 0 || recs[len(recs)-1].Kind != store.KindCheckRun {
		t.Fatalf("records = %+v", recs)
	}
}

func TestCheckRunGuards(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01X")
	s := newTestServer(t, d)
	for _, tc := range []struct {
		path   string
		form   url.Values
		status int
		want   string
	}{
		{"/checks/nope/run", url.Values{"number": {"+919990000002"}}, 404, ""},
		{"/checks/busy/run", url.Values{"number": {"12345"}}, 422, "E.164"},
		{"/checks/busy/run", url.Values{"number": {"+14155550100"}}, 422, "allowed destination prefixes"},
		{"/checks/inbound_rejected/run", url.Values{"number": {"+918000000002"}, "reject_status": {"200"}}, 422, "reject status"},
	} {
		w := postForm(t, s, tc.path, tc.form)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s %v = %d\n%s", tc.path, tc.form, w.Code, w.Body.String())
		}
	}
	if len(rec.reqs) != 0 || len(d.Checks.Runs()) != 0 {
		t.Fatalf("sent %d, runs %d", len(rec.reqs), len(d.Checks.Runs()))
	}
}

func TestCheckRunRefusedBusy(t *testing.T) {
	d := fakeDeps()
	d.Edge.(*edge.Fake).DialFn = failWith(t, "error-refused.json")
	s := newTestServer(t, d)
	w := postForm(t, s, "/checks/busy/run", url.Values{"number": {"+919990000002"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/checks#check-busy" {
		t.Fatalf("run = %d %s\n%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	body := do(t, s, http.MethodGet, "/checks", nil).Body.String()
	if !strings.Contains(body, `data-auto="match"`) || !strings.Contains(body, "POST /v1/calls 502 refused") {
		t.Fatalf("refused busy not matched:\n%s", body)
	}
}

func TestCheckRunInboundArmsPolicyAndLinks(t *testing.T) {
	d := fakeDeps()
	clk := &stepClock{now: testNow}
	d.Clock = clk.Now
	s := newTestServer(t, d)
	w := postForm(t, s, "/checks/inbound_rejected/run", url.Values{"number": {"+918000000002"}, "reject_status": {"603"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("arm = %d\n%s", w.Code, w.Body.String())
	}
	if p, ok := d.Store.DIDPolicy("+918000000002"); !ok || p.Action != model.PolicyReject || p.RejectStatus != 603 {
		t.Fatalf("policy = %+v %v", p, ok)
	}
	// An older call on the DID is not linked; the one after the run is.
	d.Store.UpdateCall("call_old", func(c *model.CallView) {
		c.Direction, c.DID, c.CreatedAt = model.DirectionInbound, "+918000000002", testNow.Add(-time.Minute)
	})
	clk.Add(time.Second)
	sip := 603
	declined := "declined"
	d.Store.UpdateCall("call_in", func(c *model.CallView) {
		c.Direction, c.DID, c.CreatedAt = model.DirectionInbound, "+918000000002", clk.Now()
		c.Final = &model.Final{Status: "canceled", Reason: &declined, EndedBy: "local", SIPStatus: &sip}
	})
	body := do(t, s, http.MethodGet, "/checks", nil).Body.String()
	run := d.Checks.Runs()[0]
	if run.CallID != "call_in" || run.Auto.State != checks.AutoMatch {
		t.Fatalf("run = %+v\n%s", run, body)
	}
	if c, _, _ := d.Store.Call("call_in"); c.CheckRunID != run.ID {
		t.Fatal("call not linked to the run")
	}
	if c, _, _ := d.Store.Call("call_old"); c.CheckRunID != "" {
		t.Fatal("older call linked")
	}
	// The chosen status is what is expected: 486 would differ.
	d.Store.SetDIDPolicy("+918000000002", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 486})
	do(t, s, http.MethodGet, "/checks", nil)
	if got := d.Checks.Runs()[0].Auto; got.State != checks.AutoDiffers || got.Field != "sip_status" {
		t.Fatalf("auto = %+v", got)
	}
}

func TestCheckResultAndExport(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01BUSY")
	pw := "trunk-secret-password"
	_ = d.Store.PutDesiredTrunk(model.DesiredTrunk{ID: "sim-1", Body: capi.TrunkPutRequest{Host: "sip.example.com",
		Auth: capi.TrunkAuthInput{Mode: "digest", Password: &pw}}})
	s := newTestServer(t, d)
	postForm(t, s, "/checks/busy/run", url.Values{"number": {"+919990000002"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}})
	run := d.Checks.Runs()[0]

	if w := postForm(t, s, "/checks/meta", url.Values{"trunk": {"sim-1"}, "provider": {"Sim"}, "tester": {"Asha"}, "date": {"10/12/2026"}}); w.Code != 422 {
		t.Fatalf("bad date = %d", w.Code)
	}
	if w := postForm(t, s, "/checks/meta", url.Values{"trunk": {"sim-1"}, "provider": {"Sim"}, "tester": {"Asha"}, "date": {"2026-12-10"}}); w.Code != 303 {
		t.Fatalf("meta = %d", w.Code)
	}
	if w := postForm(t, s, "/checks/busy/result", url.Values{"run": {run.ID}, "verdict": {"great"}}); w.Code != 422 {
		t.Fatalf("bad verdict = %d", w.Code)
	}
	if w := postForm(t, s, "/checks/answer/result", url.Values{"run": {run.ID}, "verdict": {"pass"}}); w.Code != 404 {
		t.Fatalf("run of another check = %d", w.Code)
	}
	if w := postForm(t, s, "/checks/busy/result", url.Values{"run": {run.ID}, "verdict": {"pass"}, "notes": {strings.Repeat("x", maxNotesLen+1)}}); w.Code != 422 {
		t.Fatalf("long notes = %d", w.Code)
	}
	w := postForm(t, s, "/checks/busy/result", url.Values{"run": {run.ID}, "verdict": {"pass"}, "notes": {"486 | Q.850 17\nas expected"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("result = %d", w.Code)
	}
	if r, _ := d.Checks.Run(run.ID); r.Verdict != "pass" || r.VerdictAt != testNow {
		t.Fatalf("run = %+v", r)
	}

	w = do(t, s, http.MethodGet, "/checks/export.md", nil)
	md := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="gossip-spike-sim-1-2026-12-10.md"` ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") {
		t.Fatalf("export.md = %d %v", w.Code, w.Header())
	}
	for _, want := range []string{
		"Trunk: sim-1  Provider: Sim  Date: 2026-12-10  Tested by: Asha  GosSIP version / boot id: fake / " + edge.FakeBootID,
		checks.TableHeader, "| 2.14 | Busy: SIP code + Reason | `busy` |", "call_01BUSY", `pass: 486 \| Q.850 17<br>as expected`,
		`"host": "sip.example.com"`, `"password": "[redacted]"`,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("export.md lacks %q\n%s", want, md)
		}
	}
	if strings.Contains(md, pw) {
		t.Fatal("trunk password in the export")
	}
	w = do(t, s, http.MethodGet, "/checks/export.json", nil)
	if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="gossip-spike-sim-1-2026-12-10.json"` {
		t.Fatalf("export.json = %d %v", w.Code, w.Header())
	}
	m, runs, err := checks.ParseJSON(w.Body.Bytes())
	if err != nil || m.Tester != "Asha" || len(runs) != 1 || runs[0].Verdict != "pass" || strings.Contains(w.Body.String(), pw) {
		t.Fatalf("export.json = %+v %+v %v", m, runs, err)
	}
	acts := d.Audit.(*auth.FakeAuditor).Actions()
	if !slices.Contains(acts, "check.result") || slices.Index(acts, "export") < 0 {
		t.Fatalf("audit = %v", acts)
	}
}

// TestCheckRunsSurviveRestart writes runs through the real store's sink and reads them back.
func TestCheckRunsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	mem, err := store.NewMemory(store.Options{DataDir: dir, Clock: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	d := fakeDeps()
	d.Store = mem
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01BUSY")
	s := newTestServer(t, d)
	postForm(t, s, "/checks/busy/run", url.Values{"number": {"+919990000002"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}})
	run := d.Checks.Runs()[0]
	postForm(t, s, "/checks/busy/result", url.Values{"run": {run.ID}, "verdict": {"setting"}, "notes": {"needs PAI"}})
	postForm(t, s, "/checks/meta", url.Values{"trunk": {"sim-1"}, "tester": {"Asha"}})
	if err := mem.Close(); err != nil {
		t.Fatal(err)
	}
	var b checks.Book
	if n, err := store.RestoreInto(dir, testNow.Add(time.Hour), &b); n != 1 || err != nil {
		t.Fatalf("restored %d %v", n, err)
	}
	if r := b.Runs()[0]; r.ID != run.ID || r.Verdict != "setting" || r.Notes != "needs PAI" || r.CallID != "call_01BUSY" {
		t.Fatalf("restored run = %+v", r)
	}
	if b.Meta().Tester != "Asha" {
		t.Fatalf("meta = %+v", b.Meta())
	}
}
