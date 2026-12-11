package web

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sapieonic/gossip/deploy/trunks"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/repush"
)

// routesTrunks registers the Trunks pages (§2.3). WP2.
func (s *Server) routesTrunks() {
	s.page("GET /trunks", s.trunksList)
	s.page("GET /trunks/new", s.trunkNew)
	s.page("GET /trunks/{id}/edit", s.trunkEdit)
	s.action("POST /trunks", s.trunkPut) // new trunk: the id comes from the form
	s.action("POST /trunks/{id}", s.trunkPut)
	s.action("POST /trunks/{id}/delete", s.trunkDelete)
	s.action("POST /trunks/{id}/check", s.trunkCheck)
}

// trunkRow is one line of the trunk list: the edge's trunk and/or the portal's desired one.
type trunkRow struct {
	ID            string
	Edge          *api.Trunk
	Desired       bool
	NeedsPassword bool // always false: desired trunks are never restored, so the password is held; kept until the template stops reading it
}

type trunksPage struct {
	Rows      []trunkRow
	ListError *edgeAnswer
	Templates []string
	Result    *trunkResult // after a delete or check
}

// trunkResult is the outcome of an action on one trunk, shown verbatim.
type trunkResult struct {
	Action, ID string
	Answer     *edgeAnswer
	Check      *api.TrunkCheckResult
}

func (s *Server) trunksList(w http.ResponseWriter, r *http.Request) {
	s.renderTrunks(w, r, http.StatusOK, nil)
}

func (s *Server) renderTrunks(w http.ResponseWriter, r *http.Request, status int, res *trunkResult) {
	d := trunksPage{Templates: s.trunkTemplates(), Result: res}
	byID := map[string]*trunkRow{}
	l, x, err := s.d.Edge.ListTrunks(r.Context())
	if err != nil {
		d.ListError = answerOf(x)
	} else {
		for i := range l.Items {
			t := l.Items[i]
			byID[t.Id] = &trunkRow{ID: t.Id, Edge: &t}
		}
	}
	for _, t := range s.d.Store.DesiredTrunks() {
		row := byID[t.ID]
		if row == nil {
			row = &trunkRow{ID: t.ID}
			byID[t.ID] = row
		}
		row.Desired = true
	}
	for _, row := range byID {
		d.Rows = append(d.Rows, *row)
	}
	slices.SortFunc(d.Rows, func(a, b trunkRow) int { return strings.Compare(a.ID, b.ID) })
	s.renderStatus(w, r, status, "trunks", "index", d)
}

// devTrunks holds the development-only trunk templates: the simulated trunk of the dev
// stack (scripts/testportal-dev.sh). Kept here, not in deploy/trunks (real providers).
//
//go:embed devtrunks/*.json
var devTrunks embed.FS

// SimTrunkTemplate is the template of the simulated trunk (127.0.0.2:5070, IP auth),
// offered only with INSECURE_DEV.
const SimTrunkTemplate = "simtrunk-dev"

// exampleTrunkTemplates lists the example bodies of deploy/trunks (names without .json).
func exampleTrunkTemplates() []string {
	names, _ := fs.Glob(trunks.Files, "*.json")
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, strings.TrimSuffix(n, ".json"))
	}
	return out
}

// trunkTemplates lists the templates the form offers: the examples, and with INSECURE_DEV
// the simulated trunk.
func (s *Server) trunkTemplates() []string {
	out := exampleTrunkTemplates()
	if s.d.Cfg.InsecureDev {
		out = append(out, SimTrunkTemplate)
	}
	return out
}

// trunkTemplate reads one of trunkTemplates.
func (s *Server) trunkTemplate(name string) ([]byte, error) {
	if name == SimTrunkTemplate {
		return devTrunks.ReadFile("devtrunks/" + name + ".json")
	}
	return fs.ReadFile(trunks.Files, name+".json")
}

// trunkForm holds the form's values as typed. The password is never put back in a form.
type trunkForm struct {
	ID                                        string
	New                                       bool
	Host, Port, Transport                     string
	AuthMode, AuthUsername, AuthRealm         string
	PasswordHeld                              bool // a password is held in memory ("leave empty to keep")
	RegisterEnabled                           bool
	RegisterExpiresS, RegisterContactUser     string
	NumberFormat, CountryCode, CallerIDHeader string
	AllowedPrefixes, AllowedCallerIDs         string
	InboundSourceCIDRs                        string
	MaxChannels, CPS, Codecs                  string
	OptionsEnabled, OptionsIntervalS          string // OptionsEnabled: "", "true" or "false"
	SkipValidation                            bool
}

// trunkChoices are the enum values the form offers (from the generated API).
type trunkChoices struct {
	Transports, AuthModes, NumberFormats, CallerIDHeaders []string
}

var choices = trunkChoices{
	Transports:      []string{string(api.Udp), string(api.Tcp)},
	AuthModes:       []string{string(api.TrunkAuthInputModeIp), string(api.TrunkAuthInputModeDigest)},
	NumberFormats:   []string{string(api.E164Plus), string(api.E164Digits), string(api.National0), string(api.National)},
	CallerIDHeaders: []string{string(api.From), string(api.PAssertedIdentity), string(api.PPreferredIdentity)},
}

type trunkFormPage struct {
	Form      trunkForm
	Errors    fieldErrors
	ErrorList []string
	Choices   trunkChoices
	Templates []string
	Template  string
	Answer    *edgeAnswer // the edge's answer to the PUT
}

func (s *Server) renderTrunkForm(w http.ResponseWriter, r *http.Request, status int, d trunkFormPage) {
	d.Choices, d.Templates = choices, s.trunkTemplates()
	if d.Errors == nil {
		d.Errors = fieldErrors{}
	}
	d.ErrorList = d.Errors.list()
	s.renderStatus(w, r, status, "trunks", "form", d)
}

func (s *Server) trunkNew(w http.ResponseWriter, r *http.Request) {
	d := trunkFormPage{Form: trunkForm{New: true, Port: "5060", Transport: "udp", AuthMode: "ip", NumberFormat: "e164_plus",
		CountryCode: "91", CallerIDHeader: "from", MaxChannels: "4", CPS: "1", Codecs: "pcma,pcmu"}}
	if name := r.URL.Query().Get("template"); name != "" {
		if !slices.Contains(s.trunkTemplates(), name) {
			s.renderError(w, r, http.StatusNotFound, "no trunk template "+name)
			return
		}
		raw, err := s.trunkTemplate(name)
		var body api.TrunkPutRequest
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			s.renderError(w, r, http.StatusInternalServerError, "trunk template "+name+" cannot be read")
			return
		}
		d.Form = formOfBody("", body)
		d.Form.New, d.Template = true, name
	}
	s.renderTrunkForm(w, r, http.StatusOK, d)
}

func (s *Server) desiredTrunk(id string) (model.DesiredTrunk, bool) {
	for _, t := range s.d.Store.DesiredTrunks() {
		if t.ID == id {
			return t, true
		}
	}
	return model.DesiredTrunk{}, false
}

func (s *Server) trunkEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !edge.TrunkIDPattern.MatchString(id) {
		s.renderError(w, r, http.StatusNotFound, "not a trunk id")
		return
	}
	if t, ok := s.desiredTrunk(id); ok {
		f := formOfBody(id, t.Body)
		f.PasswordHeld = t.Body.Auth.Password != nil && *t.Body.Auth.Password != ""
		s.renderTrunkForm(w, r, http.StatusOK, trunkFormPage{Form: f})
		return
	}
	l, x, err := s.d.Edge.ListTrunks(r.Context())
	if err != nil {
		s.renderTrunkForm(w, r, http.StatusBadGateway, trunkFormPage{Form: trunkForm{ID: id}, Answer: answerOf(x)})
		return
	}
	for _, t := range l.Items {
		if t.Id == id {
			s.renderTrunkForm(w, r, http.StatusOK, trunkFormPage{Form: formOfEdge(t)})
			return
		}
	}
	s.renderError(w, r, http.StatusNotFound, "no trunk "+id+" on the edge or in the portal")
}

func formOfBody(id string, b api.TrunkPutRequest) trunkForm {
	f := trunkForm{
		ID: id, Host: b.Host, Transport: string(b.Transport), AuthMode: string(b.Auth.Mode),
		AuthUsername: deref(b.Auth.Username), AuthRealm: deref(b.Auth.Realm),
		NumberFormat: string(b.NumberFormat), CountryCode: deref(b.CountryCode), CallerIDHeader: string(b.CallerIdHeader),
		MaxChannels: strconv.Itoa(b.MaxChannels), CPS: strconv.FormatFloat(float64(b.Cps), 'f', -1, 32),
	}
	if b.Port != nil {
		f.Port = strconv.Itoa(*b.Port)
	}
	if b.Register != nil {
		f.RegisterEnabled = b.Register.Enabled
		f.RegisterContactUser = deref(b.Register.ContactUser)
		if b.Register.ExpiresS != nil {
			f.RegisterExpiresS = strconv.Itoa(*b.Register.ExpiresS)
		}
	}
	if b.AllowedPrefixes != nil {
		f.AllowedPrefixes = strings.Join(*b.AllowedPrefixes, ",")
	}
	if b.AllowedCallerIds != nil {
		f.AllowedCallerIDs = strings.Join(*b.AllowedCallerIds, ",")
	}
	if b.InboundSourceCidrs != nil {
		f.InboundSourceCIDRs = strings.Join(*b.InboundSourceCidrs, ",")
	}
	if b.Codecs != nil {
		cs := make([]string, len(*b.Codecs))
		for i, c := range *b.Codecs {
			cs[i] = string(c)
		}
		f.Codecs = strings.Join(cs, ",")
	}
	if b.Options != nil {
		if b.Options.Enabled != nil {
			f.OptionsEnabled = strconv.FormatBool(*b.Options.Enabled)
		}
		if b.Options.IntervalS != nil {
			f.OptionsIntervalS = strconv.Itoa(*b.Options.IntervalS)
		}
	}
	return f
}

func formOfEdge(t api.Trunk) trunkForm {
	f := trunkForm{
		ID: t.Id, Host: t.Host, Port: strconv.Itoa(t.Port), Transport: string(t.Transport), AuthMode: string(t.Auth.Mode),
		AuthUsername: deref(t.Auth.Username), AuthRealm: deref(t.Auth.Realm),
		RegisterEnabled: t.Register.Enabled, RegisterExpiresS: strconv.Itoa(t.Register.ExpiresS), RegisterContactUser: deref(t.Register.ContactUser),
		NumberFormat: string(t.NumberFormat), CountryCode: t.CountryCode, CallerIDHeader: string(t.CallerIdHeader),
		AllowedPrefixes: strings.Join(t.AllowedPrefixes, ","), AllowedCallerIDs: strings.Join(t.AllowedCallerIds, ","),
		InboundSourceCIDRs: strings.Join(t.InboundSourceCidrs, ","),
		MaxChannels:        strconv.Itoa(t.MaxChannels), CPS: strconv.FormatFloat(float64(t.Cps), 'f', -1, 32),
		OptionsEnabled: strconv.FormatBool(t.Options.Enabled), OptionsIntervalS: strconv.Itoa(t.Options.IntervalS),
	}
	cs := make([]string, len(t.Codecs))
	for i, c := range t.Codecs {
		cs[i] = string(c)
	}
	f.Codecs = strings.Join(cs, ",")
	return f
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// splitList splits a comma, space or newline separated list; nil when empty.
func splitList(v string) *[]string {
	parts := strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
	if len(parts) == 0 {
		return nil
	}
	return &parts
}

// optInt parses an optional integer field: nil when empty, a problem when not a number.
func trunkOptInt(errs fieldErrors, field, v string) *int {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		errs.add(field, "not a whole number")
		return nil
	}
	return &n
}

// readTrunkForm reads the posted form into the form values and a request body. Values that
// do not parse (a number field with letters) are problems in errs.
func readTrunkForm(r *http.Request, errs fieldErrors) (trunkForm, api.TrunkPutRequest) {
	v := func(k string) string { return strings.TrimSpace(r.PostFormValue(k)) }
	f := trunkForm{
		Host: v("host"), Port: v("port"), Transport: v("transport"),
		AuthMode: v("auth_mode"), AuthUsername: v("auth_username"), AuthRealm: v("auth_realm"),
		RegisterEnabled: r.PostFormValue("register_enabled") == "on", RegisterExpiresS: v("register_expires_s"), RegisterContactUser: v("register_contact_user"),
		NumberFormat: v("number_format"), CountryCode: v("country_code"), CallerIDHeader: v("caller_id_header"),
		AllowedPrefixes: v("allowed_prefixes"), AllowedCallerIDs: v("allowed_caller_ids"), InboundSourceCIDRs: v("inbound_source_cidrs"),
		MaxChannels: v("max_channels"), CPS: v("cps"), Codecs: v("codecs"),
		OptionsEnabled: v("options_enabled"), OptionsIntervalS: v("options_interval_s"),
		SkipValidation: r.PostFormValue("skip_validation") == "on",
	}
	b := api.TrunkPutRequest{
		Host: f.Host, Port: trunkOptInt(errs, "port", f.Port), Transport: api.Transport(f.Transport),
		Auth:         api.TrunkAuthInput{Mode: api.TrunkAuthInputMode(f.AuthMode)},
		NumberFormat: api.NumberFormat(f.NumberFormat), CountryCode: strPtr(f.CountryCode),
		CallerIdHeader:  api.CallerIdHeader(f.CallerIDHeader),
		AllowedPrefixes: splitList(f.AllowedPrefixes), AllowedCallerIds: splitList(f.AllowedCallerIDs),
		InboundSourceCidrs: splitList(f.InboundSourceCIDRs),
	}
	if b.Auth.Mode == api.TrunkAuthInputModeDigest {
		b.Auth.Username, b.Auth.Realm = strPtr(f.AuthUsername), strPtr(f.AuthRealm)
	}
	if f.RegisterEnabled || f.RegisterExpiresS != "" || f.RegisterContactUser != "" {
		b.Register = &api.TrunkRegister{Enabled: f.RegisterEnabled, ExpiresS: trunkOptInt(errs, "register.expires_s", f.RegisterExpiresS),
			ContactUser: strPtr(f.RegisterContactUser)}
	}
	if n := trunkOptInt(errs, "max_channels", f.MaxChannels); n != nil {
		b.MaxChannels = *n
	} else if f.MaxChannels == "" {
		errs.add("max_channels", "required")
	}
	if c, err := strconv.ParseFloat(f.CPS, 32); err == nil {
		b.Cps = float32(c)
	} else {
		errs.add("cps", "not a number")
	}
	if cs := splitList(f.Codecs); cs != nil {
		codecs := make([]api.Codec, len(*cs))
		for i, c := range *cs {
			codecs[i] = api.Codec(c)
		}
		b.Codecs = &codecs
	}
	if f.OptionsEnabled != "" || f.OptionsIntervalS != "" {
		b.Options = &api.TrunkOptions{IntervalS: trunkOptInt(errs, "options.interval_s", f.OptionsIntervalS)}
		switch f.OptionsEnabled {
		case "":
		case "true", "false":
			on := f.OptionsEnabled == "true"
			b.Options.Enabled = &on
		default:
			errs.add("options.enabled", "must be true or false")
		}
	}
	return f, b
}

// trunkPut validates the form, PUTs the trunk through the pusher and, on 2xx, keeps it as
// desired (with its password, in memory only) so it is re-pushed after an edge restart.
func (s *Server) trunkPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	isNew := id == ""
	if isNew {
		id = strings.TrimSpace(r.PostFormValue("id"))
	}
	errs := fieldErrors{}
	f, body := readTrunkForm(r, errs)
	f.ID, f.New = id, isNew
	if !edge.TrunkIDPattern.MatchString(id) {
		errs.add("id", "must match "+edge.TrunkIDPattern.String())
	}
	prev, had := s.desiredTrunk(id)
	if body.Auth.Mode == api.TrunkAuthInputModeDigest {
		if pw := r.PostFormValue("auth_password"); pw != "" {
			body.Auth.Password = &pw
		} else if had && prev.Body.Auth.Password != nil && *prev.Body.Auth.Password != "" {
			kept := *prev.Body.Auth.Password
			body.Auth.Password = &kept
		}
	}
	f.PasswordHeld = had && prev.Body.Auth.Password != nil && *prev.Body.Auth.Password != ""
	if len(errs) == 0 && !f.SkipValidation {
		errs.addAll(edge.ValidateTrunk(body))
	}
	if errs["id"] != nil || (len(errs) > 0 && !f.SkipValidation) {
		s.renderTrunkForm(w, r, http.StatusUnprocessableEntity, trunkFormPage{Form: f, Errors: errs})
		return
	}
	dt := model.DesiredTrunk{ID: id, Body: body}
	x, err := s.d.Repush.SaveTrunk(r.Context(), dt)
	var keepErr *repush.KeepError
	if errors.As(err, &keepErr) {
		err = nil
	}
	s.auditEdge(r, "trunk.put", x, err, slog.String("trunk_id", id))
	page := trunkFormPage{Form: f, Errors: errs, Answer: answerOf(x)}
	if err != nil {
		status := http.StatusBadGateway
		if x.Status >= 400 && x.Status < 500 {
			status = http.StatusUnprocessableEntity
		}
		s.renderTrunkForm(w, r, status, page)
		return
	}
	if keepErr != nil {
		page.Errors.add("body", keepErr.Error())
		page.Form.PasswordHeld = body.Auth.Password != nil
		page.Form.New = false
		s.renderTrunkForm(w, r, http.StatusOK, page)
		return
	}
	// POST-redirect-GET: reloading the page that follows must not PUT the trunk again. The
	// list shows the trunk (its row highlighted) as on the edge and desired.
	http.Redirect(w, r, "/trunks#trunk-"+id, http.StatusSeeOther) //nolint:gosec // a local path: id matched TrunkIDPattern
}

func (s *Server) trunkDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !edge.TrunkIDPattern.MatchString(id) {
		s.renderError(w, r, http.StatusNotFound, "not a trunk id")
		return
	}
	x, err := s.d.Repush.DeleteTrunk(r.Context(), id) // forgets the desired trunk on 2xx or 404
	s.auditEdge(r, "trunk.delete", x, err, slog.String("trunk_id", id))
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadGateway
		if x.Status >= 400 && x.Status < 500 {
			status = x.Status
		}
	}
	s.renderTrunks(w, r, status, &trunkResult{Action: "delete", ID: id, Answer: answerOf(x)})
}

func (s *Server) trunkCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !edge.TrunkIDPattern.MatchString(id) {
		s.renderError(w, r, http.StatusNotFound, "not a trunk id")
		return
	}
	res, x, err := s.d.Edge.CheckTrunk(r.Context(), id)
	s.auditEdge(r, "trunk.check", x, err, slog.String("trunk_id", id))
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadGateway
		if x.Status >= 400 && x.Status < 500 {
			status = x.Status
		}
	}
	s.renderTrunks(w, r, status, &trunkResult{Action: "check", ID: id, Answer: answerOf(x), Check: res})
}
