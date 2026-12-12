package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/model"
	"github.com/sapieonic/gossip/internal/testportal/offer"
)

// Offers serves POST /gossip/offers: verify, decide from the DID's policy, answer, or hold
// until the offer deadline for the no_answer policy (§4.5, §4.6).
func (h *Handler) Offers(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r, OfferBodyLimit)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	err = h.v.Verify(r.Header, r.Method, h.verifyURL(r, false), body)
	sig, detail := Label(err)
	if err != nil { // guard:M19 an unsigned offer is never answered
		callID, _ := untrustedFields(body)
		h.rejectUnverified(w, r, model.EventOffer, callID, "inbound-offer", body, sig, detail)
		return
	}
	now := h.cfg.Clock()
	viol := violationsOf(contract.ValidateCallback(body))
	var o api.CallbackInboundOffer
	if err := json.Unmarshal(body, &o); err != nil || !safeID.MatchString(o.CallId) {
		if err != nil {
			viol = append(viol, "body: "+err.Error())
		}
		h.cfg.Store.AppendEvent(model.Event{
			At: now, Kind: model.EventOffer, Name: "inbound-offer", Summary: "offer without a usable call id; answered 400",
			Sig: model.SigValid, HTTPStatus: http.StatusBadRequest, Trusted: true, Violations: viol, Raw: rawJSON(body),
		})
		http.Error(w, "bad offer", http.StatusBadRequest)
		return
	}
	policy, _ := h.cfg.Store.DIDPolicy(o.Did)
	a, retry := h.offerDecision(o.EventId, func() offerAnswer {
		var sid string
		d := offer.Decide(o, policy, now, func(mode model.MediaMode, clipID string) string {
			if h.cfg.Media == nil {
				return ""
			}
			var url string
			url, sid = h.cfg.Media.NewStream(mode, clipID)
			return url
		})
		return offerAnswer{d: d, sid: sid}
	})
	d, sid := a.d, a.sid
	if retry {
		h.cfg.Store.AppendEvent(model.Event{
			At: now, CallID: o.CallId, Kind: model.EventOffer, Name: "inbound-offer",
			Summary: "retry of offer " + o.EventId + " (attempt " + attemptOf(r) + "); same answer as the first delivery",
			Sig:     model.SigValid, Trusted: true, Violations: viol, Raw: rawJSON(body),
		})
		h.answerOffer(w, r, o, d, sid, now)
		return
	}
	h.cfg.Store.UpdateCall(o.CallId, func(c *model.CallView) {
		if c.CreatedAt.IsZero() {
			c.CreatedAt = now
		}
		c.Direction = model.DirectionInbound
		setIfEmpty(&c.TraceID, model.TraceIDFromTraceParent(r.Header.Get("traceparent")))
		setIfEmpty(&c.To, o.To)
		setIfEmpty(&c.From, o.From)
		setIfEmpty(&c.TrunkID, o.TrunkId)
		setIfEmpty(&c.DID, o.Did)
		if policy.Action == model.PolicyStream {
			c.ClientRef = offer.ClientRef(o.Did)
			c.Mode, c.ClipID = policy.Mode, policy.ClipID
			if !c.Mode.Valid() {
				c.Mode = model.ModeEcho
			}
		}
	})
	policyName := policy.Action
	if policyName == "" {
		policyName = "none"
	}
	h.cfg.Store.AppendEvent(model.Event{
		At: now, CallID: o.CallId, Kind: model.EventOffer, Name: "inbound-offer",
		Summary: "offer for " + o.Did + " from " + o.From + "; policy " + policyName,
		Sig:     model.SigValid, Trusted: true, Violations: viol, Raw: rawJSON(body),
	})
	h.answerOffer(w, r, o, d, sid, now)
}

// attemptOf is the X-Gossip-Delivery-Attempt of r, or "?".
func attemptOf(r *http.Request) string {
	if n, err := strconv.Atoi(r.Header.Get("X-Gossip-Delivery-Attempt")); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	return "?"
}

// answerOffer answers (or holds) with decision d and records the answer.
func (h *Handler) answerOffer(w http.ResponseWriter, r *http.Request, o api.CallbackInboundOffer, d model.OfferDecision, sid string, now time.Time) {
	if d.Hold {
		h.hold(w, r, o, d, now)
		return
	}
	// The stream URL is a secret: the stored answer has it redacted, stream id included.
	shown := model.Redact(d.Body)
	if sid != "" {
		shown = bytes.ReplaceAll(shown, []byte(sid), []byte(model.Redacted))
	}
	h.cfg.Store.AppendEvent(model.Event{
		At: now, CallID: o.CallId, Kind: model.EventOffer, Name: "offer.answer",
		Summary: "answered " + strconv.Itoa(d.Status) + ": " + d.Note, HTTPStatus: d.Status, Trusted: true, Raw: shown,
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(d.Status)
	_, _ = w.Write(d.Body)
}

// hold keeps the request open until the edge gives up (its context ends) or the offer
// deadline plus HoldGrace passes, at most MaxHold; at most MaxHeldOffers at once, beyond
// that 503 at once (still no answer for the edge).
func (h *Handler) hold(w http.ResponseWriter, r *http.Request, o api.CallbackInboundOffer, d model.OfferDecision, now time.Time) {
	answer := func(status int, s string) {
		h.cfg.Store.AppendEvent(model.Event{
			At: h.cfg.Clock(), CallID: o.CallId, Kind: model.EventOffer, Name: "offer.answer",
			Summary: s, HTTPStatus: status, Trusted: true,
		})
	}
	select {
	case h.held <- struct{}{}:
	default:
		answer(http.StatusServiceUnavailable, "no answer: too many offers held; answered 503 at once")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer func() { <-h.held }()
	answer(0, d.Note)
	wait := o.OfferDeadlineAt.Add(HoldGrace).Sub(now)
	wait = min(max(wait, 0), MaxHold)
	select {
	case <-r.Context().Done():
		answer(0, "hold ended: the edge closed the request")
		return
	case <-h.stop:
		answer(http.StatusServiceUnavailable, "hold ended: the portal is shutting down; answered 503")
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	case <-h.cfg.After(wait):
	}
	answer(http.StatusNoContent, "hold ended after the deadline; answered 204 without a body")
	w.WriteHeader(http.StatusNoContent)
}
