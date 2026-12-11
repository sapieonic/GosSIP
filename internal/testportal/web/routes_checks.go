package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/checks"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/store"
)

// maxNotesLen bounds the tester's notes on one run.
const maxNotesLen = 2000

// rejectStatuses are the statuses an inbound reject may use (§4.6).
var rejectStatuses = []int{403, 404, 480, 486, 503, 603}

// verdicts are the §5 "Result" words.
var verdicts = []string{checks.VerdictPass, checks.VerdictFail, checks.VerdictSetting, checks.VerdictAction}

// routesChecks registers the guided checks pages and exports (§4.11). Owned by WP4.
func (s *Server) routesChecks() {
	s.page("GET /checks", s.checksPage)
	s.page("GET /checks/export.md", s.checksExportMD)
	s.page("GET /checks/export.json", s.checksExportJSON)
	s.action("POST /checks/meta", s.checksMeta)
	s.action("POST /checks/{id}/run", s.checkRun)
	s.action("POST /checks/{id}/result", s.checkResult)
	s.page("GET /partials/checks/{run}/timer", s.checkTimerPartial)
}

// recordRun writes a check run to the JSONL sink (check runs survive a restart, §4.10).
func (s *Server) recordRun(r checks.Run) {
	s.d.Store.Record(store.KindCheckRun, store.CheckRunRecord{Run: &r})
}

func (s *Server) recordMeta(m checks.Meta) {
	s.d.Store.Record(store.KindCheckRun, store.CheckRunRecord{Meta: &m})
}

// RunRow is one run of a check, for display.
type RunRow struct {
	ID, CallID, Number, Started, Observed, Verdict, Notes, VerdictAt string
	AutoState, Auto                                                  string
	Expects                                                          string    // what this run expects beyond the check (DTMF digits, reject status)
	HangUp                                                           bool      // a live call the check ends from the portal (cancel, long call)
	Timer                                                            *RunTimer // long call: answered at and talk time so far
}

// RunTimer is the talk-time timer of a long-call run, computed on the server and refreshed
// by an htmx poll while the call is live.
type RunTimer struct {
	RunID, AnsweredAt, Talk, Need string
	Live, Answered, Enough        bool
}

// CheckRow is one check on the guided checks page.
type CheckRow struct {
	Check   checks.Check
	Plan    checks.Plan
	Inbound bool
	Number  string
	Runs    []RunRow // newest first
}

// ChecksPage is the data of the guided checks page.
type ChecksPage struct {
	Meta           checks.Meta
	Trunks         []string
	TrunkID, From  string
	Rows           []CheckRow
	Verdicts       []string
	RejectStatuses []int
	Errors         []string
	Edge           *EdgeErrorView
	Failed         string // check id whose run failed
}

func autoText(a checks.AutoResult) string {
	switch a.State {
	case checks.AutoDiffers:
		return fmt.Sprintf("differs (%s: want %s, got %s)", a.Field, a.Want, a.Got)
	case "":
		return string(checks.AutoPending)
	}
	return string(a.State)
}

// refreshRuns links inbound runs to the call that arrived on their DID, then re-evaluates
// every run with a call and saves what changed.
func (s *Server) refreshRuns() {
	runs := s.d.Checks.Runs()
	s.linkInboundRuns(runs)
	for _, run := range runs {
		c, _, ok := checks.Lookup(run.CheckID)
		if !ok || run.CallID == "" {
			continue
		}
		v, evs, ok := s.d.Store.Call(run.CallID)
		if !ok {
			continue
		}
		switch {
		case c.ID == checks.IDInboundRejected && run.RejectStatus != 0:
			// The status the DID was armed with for this run, whatever its policy is now.
			c = checks.WithRejectStatus(c, run.RejectStatus)
		case c.ID == checks.IDInboundRejected: // a run restored from before RejectStatus was kept
			if p, ok := s.d.Store.DIDPolicy(run.Number); ok && p.RejectStatus != 0 {
				c = checks.WithRejectStatus(c, p.RejectStatus)
			}
		case c.ID == checks.IDDTMF && run.DTMFDigits != "":
			c = checks.WithDTMFDigits(c, run.DTMFDigits)
		}
		auto, obs := checks.Evaluate(c, v, evs), checks.Observe(v, evs)
		old, _ := s.d.Checks.Run(run.ID)
		if old.Auto == auto && old.Observed == obs && old.CallID == run.CallID {
			continue
		}
		callID := run.CallID
		if s.d.Checks.Update(run.ID, func(x *checks.Run) { x.Auto, x.Observed, x.CallID = auto, obs, callID }) == nil {
			if updated, ok := s.d.Checks.Run(run.ID); ok {
				s.recordRun(updated)
			}
		}
	}
}

// linkInboundRuns links each unlinked inbound run to the newest inbound call on its DID that
// arrived in the run's window: from the run's start until the next inbound run on the same
// DID started (that run owns later calls). A call already linked to a run is never taken
// again. It sets CallID in runs; refreshRuns saves it.
func (s *Server) linkInboundRuns(runs []checks.Run) {
	byDID := map[string][]int{} // inbound runs on each DID, oldest first
	unlinked := false
	for i, run := range runs {
		c, _, ok := checks.Lookup(run.CheckID)
		if !ok || c.Direction != model.DirectionInbound || run.Number == "" {
			continue
		}
		byDID[run.Number] = append(byDID[run.Number], i)
		unlinked = unlinked || run.CallID == ""
	}
	if !unlinked {
		return
	}
	claimed := map[string]bool{}
	for _, run := range runs {
		if run.CallID != "" {
			claimed[run.CallID] = true
		}
	}
	calls := s.d.Store.Calls(false, 0) // newest first
	for _, idx := range byDID {
		slices.SortStableFunc(idx, func(a, b int) int { return runs[a].StartedAt.Compare(runs[b].StartedAt) })
		for k, i := range idx {
			if runs[i].CallID != "" {
				continue
			}
			var until time.Time // zero: no newer run on this DID
			if k+1 < len(idx) {
				until = runs[idx[k+1]].StartedAt
			}
			s.linkInbound(&runs[i], calls, until, claimed)
		}
	}
}

// linkInbound links run to the newest unclaimed inbound call on its DID that arrived at or
// after the run started and, when until is set, before until.
func (s *Server) linkInbound(run *checks.Run, calls []model.CallView, until time.Time, claimed map[string]bool) {
	for _, c := range calls { // newest first
		if c.Direction != model.DirectionInbound || c.DID != run.Number || c.CreatedAt.Before(run.StartedAt) {
			continue
		}
		if !until.IsZero() && !c.CreatedAt.Before(until) {
			continue
		}
		if claimed[c.ID] || (c.CheckRunID != "" && c.CheckRunID != run.ID) {
			continue
		}
		runID := run.ID
		s.d.Store.UpdateCall(c.ID, func(v *model.CallView) { v.CheckRunID = runID })
		run.CallID = c.ID
		claimed[c.ID] = true
		return
	}
}

func (s *Server) checksData() ChecksPage {
	s.refreshRuns()
	p := ChecksPage{Meta: s.d.Checks.Meta(), Verdicts: verdicts, RejectStatuses: rejectStatuses,
		From: s.d.Cfg.CheckNumbers["from"]}
	if f := s.lastFrom.Load(); p.From == "" && f != nil { // else the From of the last accepted dial
		p.From = *f
	}
	for _, t := range s.d.Store.DesiredTrunks() {
		p.Trunks = append(p.Trunks, t.ID)
	}
	p.TrunkID = p.Meta.Trunk
	if !slices.Contains(p.Trunks, p.TrunkID) && len(p.Trunks) > 0 {
		p.TrunkID = p.Trunks[0]
	}
	runs := s.d.Checks.Runs()
	for _, c := range checks.Catalogue() {
		_, plan, _ := checks.Lookup(c.ID)
		row := CheckRow{Check: c, Plan: plan, Inbound: c.Direction == model.DirectionInbound, Number: s.d.Cfg.CheckNumbers[c.ID]}
		for i := len(runs) - 1; i >= 0; i-- {
			r := runs[i]
			if r.CheckID != c.ID {
				continue
			}
			if row.Number == "" {
				row.Number = r.Number
			}
			rr := RunRow{ID: r.ID, CallID: r.CallID, Number: r.Number, Started: fmtTime(r.StartedAt), Observed: r.Observed,
				Verdict: r.Verdict, Notes: r.Notes, VerdictAt: fmtTime(r.VerdictAt), AutoState: string(r.Auto.State), Auto: autoText(r.Auto)}
			if rr.AutoState == "" {
				rr.AutoState = string(checks.AutoPending)
			}
			switch {
			case r.DTMFDigits != "":
				rr.Expects = "digits " + r.DTMFDigits
			case r.RejectStatus != 0:
				rr.Expects = "reject " + strconv.Itoa(r.RejectStatus)
			}
			if r.CallID != "" && (c.ID == checks.IDCancel || c.ID == checks.IDLongCall) {
				if v, _, ok := s.d.Store.Call(r.CallID); ok && v.Live() {
					rr.HangUp = true
				}
			}
			if c.ID == checks.IDLongCall {
				rr.Timer = s.runTimer(r)
			}
			row.Runs = append(row.Runs, rr)
		}
		p.Rows = append(p.Rows, row)
	}
	return p
}

// runTimer computes the talk-time timer of a long-call run; nil without a call.
func (s *Server) runTimer(r checks.Run) *RunTimer {
	if r.CallID == "" {
		return nil
	}
	v, evs, ok := s.d.Store.Call(r.CallID)
	if !ok {
		return nil
	}
	need := time.Duration(checks.LongCallTalkMS) * time.Millisecond
	t := &RunTimer{RunID: r.ID, Live: v.Live(), Need: fmtClock(need + time.Minute)}
	at, answered := checks.AnsweredAt(evs)
	if !answered {
		return t
	}
	end := s.d.Clock()
	if v.Final != nil {
		end = at.Add(time.Duration(v.Final.TalkMS) * time.Millisecond)
	}
	talk := max(end.Sub(at), 0)
	t.Answered, t.AnsweredAt, t.Talk, t.Enough = true, at.UTC().Format("15:04:05"), fmtClock(talk), talk > need
	return t
}

// fmtClock writes d as m:ss (or h:mm:ss).
func fmtClock(d time.Duration) string {
	d = d.Truncate(time.Second)
	h, m, sec := int(d/time.Hour), int(d/time.Minute)%60, int(d/time.Second)%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%d:%02d", m, sec)
}

// checkTimerPartial serves the talk-time timer of one long-call run (polled every second
// while the call is live; a poll, so it does not keep the session alive).
func (s *Server) checkTimerPartial(w http.ResponseWriter, r *http.Request) {
	run, ok := s.d.Checks.Run(r.PathValue("run"))
	var t *RunTimer
	if ok && run.CheckID == checks.IDLongCall {
		t = s.runTimer(run)
	}
	if t == nil {
		s.renderError(w, r, http.StatusNotFound, "No timer for this run.")
		return
	}
	s.renderPartial(w, r, "checks", "runtimerpartial", t)
}

func (s *Server) checksPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "checks", "index", s.checksData())
}

func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "run_" + hex.EncodeToString(b[:])
}

// validE164 accepts + and 2 to 15 digits.
func validE164(n string) bool {
	if len(n) < 3 || len(n) > 16 || n[0] != '+' {
		return false
	}
	for _, c := range n[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (s *Server) checkFailed(w http.ResponseWriter, r *http.Request, status int, id string, errs []string, edgeErr *EdgeErrorView) {
	p := s.checksData()
	p.Errors, p.Edge, p.Failed = errs, edgeErr, id
	s.renderStatus(w, r, status, "checks", "index", p)
}

func (s *Server) tester(r *http.Request) string {
	if t := s.d.Checks.Meta().Tester; t != "" {
		return t
	}
	if sess, ok := s.d.Auth.Session(r); ok {
		return sess.User
	}
	return ""
}

func (s *Server) checkRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, plan, ok := checks.Lookup(id)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "No such check.")
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "The form could not be read.")
		return
	}
	number := formValue(r, "number")
	now := s.d.Clock()
	run := checks.Run{ID: newRunID(), CheckID: id, Number: number, Tester: s.tester(r), StartedAt: now}
	if !validE164(number) {
		s.d.Audit.Audit(r, "check.run", slog.String("check", id), slog.String("result", "invalid_number"))
		s.checkFailed(w, r, http.StatusUnprocessableEntity, id, []string{"number: an E.164 number such as +919812345678"}, nil)
		return
	}

	if c.Direction == model.DirectionInbound {
		p := model.DIDPolicy{Action: plan.Policy, Mode: plan.Mode}
		if plan.Policy == model.PolicyReject {
			p.RejectStatus = plan.RejectStatus
			if v := formValue(r, "reject_status"); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || !slices.Contains(rejectStatuses, n) {
					s.checkFailed(w, r, http.StatusUnprocessableEntity, id, []string{"reject status: one of 403, 404, 480, 486, 503, 603"}, nil)
					return
				}
				p.RejectStatus = n
			}
		}
		run.RejectStatus = p.RejectStatus
		if err := s.d.Checks.Add(run); err != nil {
			s.checkFailed(w, r, http.StatusConflict, id, []string{err.Error()}, nil)
			return
		}
		s.d.Store.SetDIDPolicy(number, p)
		s.recordRun(run)
		s.d.Audit.Audit(r, "check.run", slog.String("check", id), slog.String("did", number), slog.String("result", "armed"))
		http.Redirect(w, r, "/checks#check-"+c.ID, http.StatusSeeOther) //nolint:gosec // a local path: c.ID is a catalogue id
		return
	}

	var errs []string
	if formValue(r, "from") == "" {
		errs = append(errs, "from: the number to call from is needed, in E.164 such as +918045671234")
	}
	if id == checks.IDDTMF {
		if d := strings.ToUpper(strings.ReplaceAll(formValue(r, "digits"), " ", "")); d != "" {
			if !checks.ValidDTMF(d) {
				errs = append(errs, fmt.Sprintf("digits: 1 to %d of 0-9, *, #, A-D", checks.MaxDTMFDigits))
			}
			run.DTMFDigits = d
		}
	}
	ring := optInt("ring_timeout_s", formValue(r, "ring_timeout_s"), &errs)
	if ring == nil && plan.RingTimeoutS > 0 {
		ring = &plan.RingTimeoutS
	}
	if len(errs) > 0 {
		s.checkFailed(w, r, http.StatusUnprocessableEntity, id, errs, nil)
		return
	}
	if len(s.d.Checks.Runs()) >= checks.MaxRuns {
		s.checkFailed(w, r, http.StatusConflict, id, []string{checks.ErrBookFull.Error()}, nil)
		return
	}
	out := s.dial(r, DialInput{To: number, From: formValue(r, "from"), TrunkID: formValue(r, "trunk_id"),
		ClientRef: "tp-check-" + id, IdemKey: newIdemKey(), Mode: plan.Mode, RingTimeoutS: ring, CheckRunID: run.ID})
	if len(out.Errors) > 0 || out.CallID == "" {
		s.d.Audit.Audit(r, "check.run", slog.String("check", id), slog.String("result", "not_dialled"))
		s.checkFailed(w, r, http.StatusUnprocessableEntity, id, out.Errors, out.Edge)
		return
	}
	run.CallID = out.CallID
	if err := s.d.Checks.Add(run); err != nil {
		s.checkFailed(w, r, http.StatusConflict, id, []string{err.Error()}, nil)
		return
	}
	s.recordRun(run)
	s.d.Audit.Audit(r, "check.run", slog.String("check", id), slog.String("call_id", out.CallID), slog.String("result", strconv.Itoa(out.HTTPStatus)))
	if out.Edge != nil { // refused before any 1xx: the result is already known
		http.Redirect(w, r, "/checks#check-"+c.ID, http.StatusSeeOther) //nolint:gosec // a local path: c.ID is a catalogue id
		return
	}
	http.Redirect(w, r, "/calls/"+pathEscapeID(out.CallID), http.StatusSeeOther)
}

func (s *Server) checkResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "The form could not be read.")
		return
	}
	runID := formValue(r, "run")
	run, ok := s.d.Checks.Run(runID)
	if !ok || run.CheckID != id {
		s.renderError(w, r, http.StatusNotFound, "No such run of this check.")
		return
	}
	verdict := formValue(r, "verdict")
	if verdict != "" && !slices.Contains(verdicts, verdict) {
		s.checkFailed(w, r, http.StatusUnprocessableEntity, id, []string{"verdict: pass, fail, setting or action"}, nil)
		return
	}
	notes := strings.TrimSpace(r.PostFormValue("notes"))
	if len(notes) > maxNotesLen {
		s.checkFailed(w, r, http.StatusUnprocessableEntity, id, []string{fmt.Sprintf("notes: at most %d characters", maxNotesLen)}, nil)
		return
	}
	now := s.d.Clock()
	if err := s.d.Checks.Update(runID, func(x *checks.Run) { x.Verdict, x.Notes, x.VerdictAt = verdict, notes, now }); err != nil {
		s.renderError(w, r, http.StatusNotFound, "No such run.")
		return
	}
	if updated, ok := s.d.Checks.Run(runID); ok {
		s.recordRun(updated)
	}
	s.d.Audit.Audit(r, "check.result", slog.String("check", id), slog.String("call_id", run.CallID), slog.String("result", verdict))
	http.Redirect(w, r, "/checks#check-"+run.CheckID, http.StatusSeeOther) //nolint:gosec // a local path: a catalogue id
}

func (s *Server) checksMeta(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "The form could not be read.")
		return
	}
	m := s.d.Checks.Meta()
	m.Trunk, m.Provider, m.Tester, m.Date = formValue(r, "trunk"), formValue(r, "provider"), formValue(r, "tester"), formValue(r, "date")
	if m.Date != "" {
		if _, err := time.Parse(time.DateOnly, m.Date); err != nil {
			s.checkFailed(w, r, http.StatusUnprocessableEntity, "", []string{"date: YYYY-MM-DD"}, nil)
			return
		}
	}
	s.d.Checks.SetMeta(m)
	s.recordMeta(m)
	s.d.Audit.Audit(r, "check.result", slog.String("result", "meta"))
	http.Redirect(w, r, "/checks", http.StatusSeeOther)
}

// exportMeta completes the meta for an export: edge version and boot id, today's date if
// none, and the trunk's last pushed body (password redacted) as the settings block.
func (s *Server) exportMeta() checks.Meta {
	m := s.d.Checks.Meta()
	st := s.d.Repush.Status()
	m.Version, m.BootID = st.Version, st.BootID
	if m.Date == "" {
		m.Date = s.d.Clock().UTC().Format(time.DateOnly)
	}
	m.SettingsJSON = ""
	for _, t := range s.d.Store.DesiredTrunks() {
		if t.ID != m.Trunk {
			continue
		}
		b, err := json.Marshal(t.Body)
		if err != nil {
			break
		}
		b = model.Redact(b)
		var v any
		if json.Unmarshal(b, &v) == nil {
			if ind, err := json.MarshalIndent(v, "", "  "); err == nil {
				b = ind
			}
		}
		m.SettingsJSON = string(b)
	}
	return m
}

// exportName is a safe file name for the exports.
func exportName(m checks.Meta, ext string) string {
	clean := func(s string) string {
		return strings.Map(func(c rune) rune {
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
				return c
			case c >= 'A' && c <= 'Z':
				return c + 'a' - 'A'
			}
			return '-'
		}, s)
	}
	name := "gossip-spike"
	if m.Trunk != "" {
		name += "-" + clean(m.Trunk)
	}
	return name + "-" + clean(m.Date) + ext
}

func (s *Server) checksExportMD(w http.ResponseWriter, r *http.Request) {
	s.refreshRuns()
	m := s.exportMeta()
	b := checks.ExportMarkdown(m, s.d.Checks.Runs())
	s.d.Audit.Audit(r, "export", slog.String("result", "md"))
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportName(m, ".md")+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(b)
}

func (s *Server) checksExportJSON(w http.ResponseWriter, r *http.Request) {
	s.refreshRuns()
	m := s.exportMeta()
	b, err := checks.ExportJSON(m, s.d.Checks.Runs())
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "The export failed.")
		return
	}
	s.d.Audit.Audit(r, "export", slog.String("result", "json"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportName(m, ".json")+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(b)
}
