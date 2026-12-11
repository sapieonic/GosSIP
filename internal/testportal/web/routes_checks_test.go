package web

import (
	"maps"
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
		{"/checks/busy/run", url.Values{"number": {"+14155550100"}, "from": {"+919990009999"}}, 422, "allowed destination prefixes"},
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
	if run.RejectStatus != 603 || !strings.Contains(body, `data-testid="run-expects">reject 603<`) {
		t.Fatalf("run does not keep its reject status: %+v", run)
	}
	// The run keeps the status it was armed with: changing the DID's policy afterwards
	// (another run, the DIDs page) does not change what this run expects.
	d.Store.SetDIDPolicy("+918000000002", model.DIDPolicy{Action: model.PolicyReject, RejectStatus: 486})
	do(t, s, http.MethodGet, "/checks", nil)
	if got := d.Checks.Runs()[0].Auto; got.State != checks.AutoMatch {
		t.Fatalf("auto after a policy change = %+v", got)
	}
	// A run armed with 486 expects 486, so the 603 call would differ.
	v, evs := mustCall(t, d, "call_in")
	if got := checks.Evaluate(checks.WithRejectStatus(mustCheck(t, checks.IDInboundRejected), 486), v, evs); got.State != checks.AutoDiffers || got.Field != "sip_status" {
		t.Fatalf("486 against a 603 call = %+v", got)
	}
}

func mustCheck(t *testing.T, id string) checks.Check {
	t.Helper()
	c, _, ok := checks.Lookup(id)
	if !ok {
		t.Fatalf("no check %s", id)
	}
	return c
}

// mustCall returns a call and its events (for checks.Evaluate).
func mustCall(t *testing.T, d Deps, id string) (model.CallView, []model.Event) {
	t.Helper()
	v, evs, ok := d.Store.Call(id)
	if !ok {
		t.Fatalf("no call %s", id)
	}
	return v, evs
}

// TestCheckDTMFDigits: the digits entered on /checks are kept on the run and compared with
// the dtmf frames received; bad digits are refused before dialling.
func TestCheckDTMFDigits(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01DTMF")
	s := newTestServer(t, d)
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); !strings.Contains(body, `name="digits"`) {
		t.Fatal("no digits field on /checks")
	}
	if w := postForm(t, s, "/checks/dtmf/run", url.Values{"number": {"+919990000010"}, "digits": {"12x"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusUnprocessableEntity || len(rec.reqs) != 0 {
		t.Fatalf("bad digits = %d, %d dials", w.Code, len(rec.reqs))
	}
	if w := postForm(t, s, "/checks/dtmf/run", url.Values{"number": {"+919990000010"}, "digits": {"1 2 3 #"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("run = %d\n%s", w.Code, w.Body)
	}
	if run := d.Checks.Runs()[0]; run.DTMFDigits != "123#" {
		t.Fatalf("run = %+v", run)
	}
	d.Store.UpdateCall("call_01DTMF", func(c *model.CallView) {
		c.WS.Counts = map[string]int{"in:dtmf": 3}
		c.Final = &model.Final{Status: "completed", EndedBy: "remote", Answered: true}
	})
	for _, digit := range []string{"1", "2", "4"} {
		d.Store.AppendEvent(model.Event{CallID: "call_01DTMF", Kind: model.EventWS, Name: "dtmf", Trusted: true,
			Raw: []byte(`{"event":"dtmf","digit":"` + digit + `"}`)})
	}
	do(t, s, http.MethodGet, "/checks", nil)
	if got := d.Checks.Runs()[0].Auto; got.State != checks.AutoDiffers || got.Field != "dtmf digits" || got.Want != "123#" || got.Got != "124" {
		t.Fatalf("auto = %+v", got)
	}
	for _, digit := range []string{"#"} {
		d.Store.AppendEvent(model.Event{CallID: "call_01DTMF", Kind: model.EventWS, Name: "dtmf", Trusted: true,
			Raw: []byte(`{"event":"dtmf","digit":"` + digit + `"}`)})
	}
	// Still differs: 124# is not 123#. Without digits entered, any dtmf frame would do.
	do(t, s, http.MethodGet, "/checks", nil)
	if got := d.Checks.Runs()[0].Auto; got.State != checks.AutoDiffers {
		t.Fatalf("auto = %+v", got)
	}
}

// TestCheckHangUpShortcut: a live cancel run has a Hang up button on /checks that hangs up
// through the edge and comes back to the check.
func TestCheckHangUpShortcut(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01CANCEL")
	s := newTestServer(t, d)
	if w := postForm(t, s, "/checks/cancel/run", url.Values{"number": {"+919990000006"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("run = %d", w.Code)
	}
	d.Store.UpdateCall("call_01CANCEL", func(c *model.CallView) { c.EdgeState = "ringing" })
	body := do(t, s, http.MethodGet, "/checks", nil).Body.String()
	if !strings.Contains(body, `action="/calls/call_01CANCEL/hangup"`) || !strings.Contains(body, `name="back" value="cancel"`) {
		t.Fatalf("no hang-up shortcut:\n%s", body)
	}
	w := postForm(t, s, "/calls/call_01CANCEL/hangup", url.Values{"back": {"cancel"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/checks#check-cancel" ||
		!slices.Contains(d.Edge.(*edge.Fake).Calls(), "Hangup call_01CANCEL") {
		t.Fatalf("hang up = %d %q %v", w.Code, w.Header().Get("Location"), d.Edge.(*edge.Fake).Calls())
	}
	// Anything but a check id goes back to the call page (no open redirect).
	w = postForm(t, s, "/calls/call_01CANCEL/hangup", url.Values{"back": {"https://evil.example/"}})
	if w.Header().Get("Location") != "/calls/call_01CANCEL" {
		t.Fatalf("back to %q", w.Header().Get("Location"))
	}
	// Once the call has ended, the button goes.
	d.Store.UpdateCall("call_01CANCEL", func(c *model.CallView) { c.Final = &model.Final{Status: "canceled"} })
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); strings.Contains(body, `data-testid="run-hangup"`) {
		t.Fatal("hang-up shortcut on an ended call")
	}
}

// TestLongCallTimer: a live long-call run shows when it was answered and the talk time so
// far, computed on the server; the timer partial polls under /partials/ while the call is
// live and stops once it has ended.
func TestLongCallTimer(t *testing.T) {
	d := fakeDeps()
	clk := &stepClock{now: testNow}
	d.Clock = clk.Now
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01LONG")
	s := newTestServer(t, d)
	if w := postForm(t, s, "/checks/long_call/run", url.Values{"number": {"+919990000008"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("run = %d", w.Code)
	}
	run := d.Checks.Runs()[0]
	timer := "/partials/checks/" + run.ID + "/timer"
	if w := do(t, s, http.MethodGet, timer, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Not answered yet") ||
		!strings.Contains(w.Body.String(), `hx-get="`+timer+`"`) {
		t.Fatalf("timer before answer = %d\n%s", w.Code, w.Body)
	}
	d.Store.AppendEvent(model.Event{At: clk.Now(), CallID: "call_01LONG", Kind: model.EventCallback, Name: "answer", Trusted: true})
	clk.Add(2*time.Minute + 5*time.Second)
	w := do(t, s, http.MethodGet, timer, nil)
	if body := w.Body.String(); !strings.Contains(body, "Answered 12:00:00 UTC · talk 2:05") || !strings.Contains(body, `data-enough="false"`) {
		t.Fatalf("timer = %s", body)
	}
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); !strings.Contains(body, `data-testid="run-timer"`) ||
		!strings.Contains(body, `data-testid="run-hangup"`) {
		t.Fatalf("/checks lacks the timer or hang-up:\n%s", body)
	}
	clk.Add(10 * time.Minute)
	d.Store.UpdateCall("call_01LONG", func(c *model.CallView) {
		c.Final = &model.Final{Status: "completed", EndedBy: "local", Answered: true, TalkMS: 725_000}
	})
	w = do(t, s, http.MethodGet, timer, nil)
	if body := w.Body.String(); !strings.Contains(body, "talk 12:05") || strings.Contains(body, "hx-get") || !strings.Contains(body, `data-enough="true"`) {
		t.Fatalf("timer after the end = %s", body)
	}
	if w := do(t, s, http.MethodGet, "/partials/checks/run_nope/timer", nil); w.Code != 404 {
		t.Fatalf("unknown run = %d", w.Code)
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

// Inbound runs on one DID each own the calls that arrived from their start until the next
// run on that DID started: an older unlinked run never takes the call of a newer run, and
// two runs never share a call.
func TestCheckRunInboundLinksToItsOwnRun(t *testing.T) {
	d := fakeDeps()
	clk := &stepClock{now: testNow}
	d.Clock = clk.Now
	s := newTestServer(t, d)
	const did = "+918000000001"
	arm := func(check string, v url.Values) {
		t.Helper()
		v.Set("number", did)
		if w := postForm(t, s, "/checks/"+check+"/run", v); w.Code != http.StatusSeeOther {
			t.Fatalf("arm %s = %d\n%s", check, w.Code, w.Body.String())
		}
	}
	call := func(id string) {
		d.Store.UpdateCall(id, func(c *model.CallView) {
			c.Direction, c.DID, c.CreatedAt = model.DirectionInbound, did, clk.Now()
		})
	}
	arm("inbound_routed", url.Values{}) // run A: a call arrives
	clk.Add(time.Second)
	call("call_a")
	clk.Add(time.Minute)
	arm("inbound_rejected", url.Values{"reject_status": {"486"}}) // run B: no call before C
	clk.Add(time.Minute)
	arm("inbound_timeout", url.Values{}) // run C: two calls; the newest is its call
	clk.Add(time.Second)
	call("call_c1")
	clk.Add(time.Second)
	call("call_c2")
	do(t, s, http.MethodGet, "/checks", nil)
	got := map[string]string{}
	for _, r := range d.Checks.Runs() {
		got[r.CheckID] = r.CallID
	}
	want := map[string]string{"inbound_routed": "call_a", "inbound_rejected": "", "inbound_timeout": "call_c2"}
	if !maps.Equal(got, want) {
		t.Fatalf("links = %v, want %v", got, want)
	}
	// A later page view does not move the calls.
	do(t, s, http.MethodGet, "/checks", nil)
	for _, r := range d.Checks.Runs() {
		if r.CallID != want[r.CheckID] {
			t.Fatalf("after a second view %s = %q", r.CheckID, r.CallID)
		}
	}
}

// The checks page fills From from CHECK_NUMBERS["from"], else from the last dial the edge
// accepted; From is required, and a run without it is refused with a plain message.
func TestChecksFromDefault(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01FROM")
	s := newTestServer(t, d)
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); !strings.Contains(body, `name="from" value="" inputmode="tel" autocomplete="off" required`) {
		t.Fatalf("empty From not required:\n%s", body)
	}
	w := postForm(t, s, "/checks/busy/run", url.Values{"number": {"+919990000002"}, "trunk_id": {"sim-1"}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "the number to call from is needed") || len(rec.reqs) != 0 {
		t.Fatalf("run without From = %d, %d dials\n%s", w.Code, len(rec.reqs), w.Body.String())
	}
	if w := postForm(t, s, "/checks/busy/run", url.Values{"number": {"+919990000002"}, "from": {"+919990001111"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("run = %d\n%s", w.Code, w.Body.String())
	}
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); !strings.Contains(body, `name="from" value="&#43;919990001111"`) {
		t.Fatalf("From of the last dial not offered:\n%s", body)
	}
	d.Cfg.CheckNumbers = map[string]string{"from": "+919990009999"}
	s = newTestServer(t, d)
	s.lastFrom.Store(ptrTo("+919990001111"))
	if body := do(t, s, http.MethodGet, "/checks", nil).Body.String(); !strings.Contains(body, `name="from" value="&#43;919990009999"`) {
		t.Fatalf("configured From not preferred:\n%s", body)
	}
}

func ptrTo[T any](v T) *T { return &v }

// Every run whose call is live offers Hang up (muted, DTMF, far-end BYE, inbound … not only
// cancel and long call).
func TestCheckHangUpForAnyLiveRun(t *testing.T) {
	d := fakeDeps()
	var rec dialRecorder
	d.Edge.(*edge.Fake).DialFn = rec.ok("call_01MUTED")
	s := newTestServer(t, d)
	if w := postForm(t, s, "/checks/muted/run", url.Values{"number": {"+919990000009"}, "from": {"+919990009999"}, "trunk_id": {"sim-1"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("run = %d", w.Code)
	}
	if w := postForm(t, s, "/checks/inbound_routed/run", url.Values{"number": {"+918000000001"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("arm = %d", w.Code)
	}
	d.Store.UpdateCall("call_01IN", func(c *model.CallView) {
		c.Direction, c.DID, c.CreatedAt = model.DirectionInbound, "+918000000001", testNow
	})
	body := do(t, s, http.MethodGet, "/checks", nil).Body.String()
	for _, want := range []string{`action="/calls/call_01MUTED/hangup"`, `name="back" value="muted"`,
		`action="/calls/call_01IN/hangup"`, `name="back" value="inbound_routed"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %s:\n%s", want, body)
		}
	}
}
