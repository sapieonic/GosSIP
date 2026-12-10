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
}

// recorder is the JSONL sink of store.Memory (check runs survive a restart, §4.10). The
// model.Store seam has no such method, so it is optional.
type recorder interface {
	Record(kind string, data any)
}

func (s *Server) recordRun(r checks.Run) {
	if rec, ok := s.d.Store.(recorder); ok {
		rec.Record(store.KindCheckRun, store.CheckRunRecord{Run: &r})
	}
}

func (s *Server) recordMeta(m checks.Meta) {
	if rec, ok := s.d.Store.(recorder); ok {
		rec.Record(store.KindCheckRun, store.CheckRunRecord{Meta: &m})
	}
}

// RunRow is one run of a check, for display.
type RunRow struct {
	ID, CallID, Number, Started, Observed, Verdict, Notes, VerdictAt string
	AutoState, Auto                                                  string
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
	var calls []model.CallView
	for _, run := range runs {
		c, _, ok := checks.Lookup(run.CheckID)
		if !ok {
			continue
		}
		if run.CallID == "" && c.Direction == model.DirectionInbound && run.Number != "" {
			if calls == nil {
				calls = s.d.Store.Calls(false, 0)
			}
			s.linkInbound(&run, calls)
		}
		if run.CallID == "" {
			continue
		}
		v, evs, ok := s.d.Store.Call(run.CallID)
		if !ok {
			continue
		}
		if c.ID == checks.IDInboundRejected {
			if p, ok := s.d.Store.DIDPolicy(run.Number); ok && p.RejectStatus != 0 {
				c = checks.WithRejectStatus(c, p.RejectStatus)
			}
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

// linkInbound links an inbound run to the newest inbound call on its DID that arrived after
// the run started and belongs to no other run.
func (s *Server) linkInbound(run *checks.Run, calls []model.CallView) {
	for _, c := range calls { // newest first
		if c.Direction != model.DirectionInbound || c.DID != run.Number || c.CreatedAt.Before(run.StartedAt) {
			continue
		}
		if c.CheckRunID != "" && c.CheckRunID != run.ID {
			continue
		}
		runID := run.ID
		s.d.Store.UpdateCall(c.ID, func(v *model.CallView) { v.CheckRunID = runID })
		run.CallID = c.ID
		return
	}
}

func (s *Server) checksData() ChecksPage {
	s.refreshRuns()
	p := ChecksPage{Meta: s.d.Checks.Meta(), Verdicts: verdicts, RejectStatuses: rejectStatuses,
		From: s.d.Cfg.CheckNumbers["from"]}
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
			row.Runs = append(row.Runs, rr)
		}
		p.Rows = append(p.Rows, row)
	}
	return p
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
