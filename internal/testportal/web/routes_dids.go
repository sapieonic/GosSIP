package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// routesDIDs registers the DIDs pages and the dev inbound button (§2.3). WP2.
func (s *Server) routesDIDs() {
	s.page("GET /dids", func(w http.ResponseWriter, r *http.Request) { s.renderDIDs(w, r, http.StatusOK, didsPage{}) })
	s.action("POST /dids", s.didPut) // new DID: the number comes from the form
	s.action("POST /dids/{n}", s.didPut)
	s.action("POST /dids/{n}/delete", s.didDelete)
	s.action("POST /dids/{n}/policy", s.didPolicy)
	s.action("POST /dev/inbound", s.devInbound)
}

// Values the DID policy form allows (§4.6).
var (
	rejectStatuses = []int{403, 404, 480, 486, 503, 603}
	policyActions  = []string{model.PolicyStream, model.PolicyReject, model.PolicyNoAnswer, model.PolicyInvalid}
	clipIDPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	dtmfPattern    = regexp.MustCompile(`^[0-9*#A-D]{0,32}$`)
)

// Bounds of max_duration_s in an offer answer (inbound-offer-response.json).
const (
	minOfferDuration = 10
	maxOfferDuration = 14400
)

// Dev defaults (§8.2).
const (
	devCaller     = "+919990009999"
	devHookLimit  = 4 << 10
	devHookTimout = 5 * time.Second
)

type didRow struct {
	Number    string
	Edge      *api.Did
	Desired   bool
	Policy    model.DIDPolicy
	HasPolicy bool
}

type didsPage struct {
	Rows      []didRow
	ListError *edgeAnswer
	OfferURL  string

	// The DID form (new or after a failed put).
	Form      didForm
	Errors    fieldErrors
	ErrorList []string
	Answer    *edgeAnswer
	Message   string

	// The policy form that failed, by number.
	PolicyNumber string
	PolicyErrors []string

	Actions        []string
	Modes          []model.MediaMode
	RejectStatuses []int

	DevInbound bool // the "place simulated inbound call" form
	Dev        devForm
	DevResult  string
	DevError   string
}

type didForm struct {
	Number, TrunkID, FallbackClipID string
	SkipValidation                  bool
}

type devForm struct {
	To, From, ByeAfterS, DTMF string
}

func (s *Server) renderDIDs(w http.ResponseWriter, r *http.Request, status int, d didsPage) {
	d.OfferURL = s.d.Cfg.OfferURL
	d.Actions, d.Modes, d.RejectStatuses = policyActions, model.Modes, rejectStatuses
	d.DevInbound = s.devHookEnabled()
	if d.Dev.From == "" {
		d.Dev.From = devCaller
	}
	if d.Errors == nil {
		d.Errors = fieldErrors{}
	}
	d.ErrorList = d.Errors.list()
	byNumber := map[string]*didRow{}
	l, x, err := s.d.Edge.ListDIDs(r.Context())
	if err != nil {
		d.ListError = answerOf(x)
	} else {
		for i := range l.Items {
			did := l.Items[i]
			byNumber[did.Number] = &didRow{Number: did.Number, Edge: &did}
		}
	}
	for _, dd := range s.d.Store.DesiredDIDs() {
		row := byNumber[dd.Number]
		if row == nil {
			row = &didRow{Number: dd.Number}
			byNumber[dd.Number] = row
		}
		row.Desired = true
	}
	for _, row := range byNumber {
		row.Policy, row.HasPolicy = s.d.Store.DIDPolicy(row.Number)
		d.Rows = append(d.Rows, *row)
	}
	slices.SortFunc(d.Rows, func(a, b didRow) int { return strings.Compare(a.Number, b.Number) })
	s.renderStatus(w, r, status, "dids", "index", d)
}

// didPut validates the form, PUTs the DID with offer_url = public URL + /gossip/offers
// through the pusher and, on 2xx, keeps it as desired.
func (s *Server) didPut(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("n")
	if n == "" {
		n = strings.TrimSpace(r.PostFormValue("number"))
	}
	f := didForm{
		Number: n, TrunkID: strings.TrimSpace(r.PostFormValue("trunk_id")),
		FallbackClipID: strings.TrimSpace(r.PostFormValue("fallback_clip_id")),
		SkipValidation: r.PostFormValue("skip_validation") == "on",
	}
	errs := fieldErrors{}
	if !edge.E164Pattern.MatchString(n) {
		errs.add("number", "must be E.164, for example +918000000001")
	}
	offer := s.d.Cfg.OfferURL
	body := api.DidPutRequest{TrunkId: f.TrunkID, OfferUrl: &offer, FallbackClipId: strPtr(f.FallbackClipID)}
	if !f.SkipValidation {
		errs.addAll(edge.ValidateDID(body))
	}
	if errs["number"] != nil || (len(errs) > 0 && !f.SkipValidation) {
		s.renderDIDs(w, r, http.StatusUnprocessableEntity, didsPage{Form: f, Errors: errs})
		return
	}
	dd := model.DesiredDID{Number: n, Body: body}
	x, err := s.d.Repush.PushDID(r.Context(), dd)
	s.auditEdge(r, "did.put", x, err, slog.String("did", n))
	page := didsPage{Form: f, Errors: errs, Answer: answerOf(x)}
	if err != nil {
		status := http.StatusBadGateway
		if x.Status >= 400 && x.Status < 500 {
			status = http.StatusUnprocessableEntity
		}
		s.renderDIDs(w, r, status, page)
		return
	}
	if err := s.d.Store.PutDesiredDID(dd); err != nil {
		page.Errors.add("body", "pushed, but not kept for re-push: "+err.Error())
	} else {
		page.Message = "DID " + n + " pushed."
		page.Form = didForm{}
	}
	s.renderDIDs(w, r, http.StatusOK, page)
}

func (s *Server) didDelete(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("n")
	if !edge.E164Pattern.MatchString(n) {
		s.renderError(w, r, http.StatusNotFound, "not an E.164 number")
		return
	}
	x, err := s.d.Edge.DeleteDID(r.Context(), n)
	s.auditEdge(r, "did.delete", x, err, slog.String("did", n))
	status := http.StatusOK
	if err == nil || x.Status == http.StatusNotFound {
		s.d.Store.DeleteDesiredDID(n)
	}
	if err != nil {
		status = http.StatusBadGateway
		if x.Status >= 400 && x.Status < 500 {
			status = x.Status
		}
	}
	s.renderDIDs(w, r, status, didsPage{Answer: answerOf(x), Message: "DELETE " + n})
}

// readPolicy reads and checks the policy form.
func readPolicy(r *http.Request) (model.DIDPolicy, []string) {
	var probs []string
	p := model.DIDPolicy{
		Action: r.PostFormValue("action"),
		Mode:   model.MediaMode(r.PostFormValue("mode")),
		ClipID: strings.TrimSpace(r.PostFormValue("clip_id")),
		Record: r.PostFormValue("record") == "on",
	}
	switch p.Action {
	case model.PolicyStream:
		if !p.Mode.Valid() {
			probs = append(probs, "mode: choose one of echo, tone, silence, clip, browser")
		}
		if p.Mode == model.ModeClip && !clipIDPattern.MatchString(p.ClipID) {
			probs = append(probs, "clip_id: a clip id is needed for mode clip")
		}
		if p.Mode != model.ModeClip {
			p.ClipID = ""
		}
		if v := strings.TrimSpace(r.PostFormValue("max_duration_s")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < minOfferDuration || n > maxOfferDuration {
				probs = append(probs, "max_duration_s: a whole number from 10 to 14400, or empty for the edge's default")
			} else {
				p.MaxDurationS = n
			}
		}
	case model.PolicyReject:
		n, err := strconv.Atoi(r.PostFormValue("reject_status"))
		if err != nil || !slices.Contains(rejectStatuses, n) {
			probs = append(probs, "reject_status: one of 403, 404, 480, 486, 503, 603")
		}
		p = model.DIDPolicy{Action: p.Action, RejectStatus: n}
	case model.PolicyNoAnswer, model.PolicyInvalid:
		p = model.DIDPolicy{Action: p.Action}
	default:
		probs = append(probs, "action: one of stream, reject, no_answer, invalid")
	}
	return p, probs
}

func (s *Server) didPolicy(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("n")
	if !edge.E164Pattern.MatchString(n) {
		s.renderError(w, r, http.StatusNotFound, "not an E.164 number")
		return
	}
	p, probs := readPolicy(r)
	if len(probs) > 0 {
		s.d.Audit.Audit(r, "did.policy", slog.String("did", n), slog.String("result", "invalid"))
		s.renderDIDs(w, r, http.StatusUnprocessableEntity, didsPage{PolicyNumber: n, PolicyErrors: probs})
		return
	}
	s.d.Store.SetDIDPolicy(n, p)
	s.d.Audit.Audit(r, "did.policy", slog.String("did", n), slog.String("result", "ok"), slog.String("policy", p.Action))
	s.renderDIDs(w, r, http.StatusOK, didsPage{Message: "Offer policy of " + n + " saved: " + p.Action + "."})
}

// devHookEnabled reports whether the dev "place simulated inbound call" form is on: a hook
// is configured, the portal is in INSECURE_DEV and the hook is a plain http URL on a
// loopback address (config checks this too; the portal never posts anywhere else).
func (s *Server) devHookEnabled() bool {
	hook := s.d.Cfg.DevSimtrunkHook
	if hook == "" || !s.d.Cfg.InsecureDev {
		return false
	}
	u, err := url.Parse(hook)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback() // guard:M23 the dev hook is loopback only
}

// devInbound asks the simulated trunk's hook to call a DID (§8.2). 404 unless the dev hook
// is enabled.
func (s *Server) devInbound(w http.ResponseWriter, r *http.Request) {
	if !s.devHookEnabled() {
		http.NotFound(w, r)
		return
	}
	f := devForm{
		To: strings.TrimSpace(r.PostFormValue("to")), From: strings.TrimSpace(r.PostFormValue("from")),
		ByeAfterS: strings.TrimSpace(r.PostFormValue("bye_after_s")), DTMF: strings.TrimSpace(r.PostFormValue("dtmf")),
	}
	var probs []string
	req := map[string]any{"to": f.To}
	if !edge.E164Pattern.MatchString(f.To) {
		probs = append(probs, "to: must be E.164")
	}
	if f.From != "" {
		if !edge.E164Pattern.MatchString(f.From) {
			probs = append(probs, "from: must be E.164")
		}
		req["from"] = f.From
	}
	if f.ByeAfterS != "" {
		n, err := strconv.Atoi(f.ByeAfterS)
		if err != nil || n < 0 || n > 3600 {
			probs = append(probs, "bye_after_s: a whole number from 0 to 3600")
		}
		req["bye_after_s"] = n
	}
	if f.DTMF != "" {
		if !dtmfPattern.MatchString(f.DTMF) {
			probs = append(probs, "dtmf: up to 32 of 0-9 * # A-D")
		}
		req["dtmf"] = f.DTMF
	}
	if len(probs) > 0 {
		s.renderDIDs(w, r, http.StatusUnprocessableEntity, didsPage{Dev: f, DevError: strings.Join(probs, "; ")})
		return
	}
	out, err := s.postDevHook(r.Context(), req)
	res := "ok"
	if err != nil {
		res = "failed"
	}
	s.d.Audit.Audit(r, "dev.inbound", slog.String("did", f.To), slog.String("result", res))
	if err != nil {
		s.renderDIDs(w, r, http.StatusBadGateway, didsPage{Dev: f, DevError: err.Error()})
		return
	}
	s.renderDIDs(w, r, http.StatusOK, didsPage{Dev: f, DevResult: out})
}

// postDevHook POSTs body as JSON to <hook>/dial, with no Origin or Sec-Fetch-* headers (the
// hook refuses them), no redirects and a small answer limit.
func (s *Server) postDevHook(ctx context.Context, body map[string]any) (string, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, devHookTimout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(s.d.Cfg.DevSimtrunkHook, "/")+"/dial", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{
		Transport:     &http.Transport{}, // no proxy: the hook is on loopback
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := cl.Do(req)
	if err != nil {
		return "", errors.New("simulated trunk hook: " + strings.TrimPrefix(err.Error(), "Post "))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, devHookLimit))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("simulated trunk hook answered HTTP " + strconv.Itoa(resp.StatusCode) + ": " + string(out))
	}
	return string(out), nil
}
