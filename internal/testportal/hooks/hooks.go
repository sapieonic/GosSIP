// Package hooks serves the endpoints the edge calls on the portal: signed callbacks, inbound
// offers and the media WebSocket upgrade (docs/test-portal-design.md §4.5). Every request
// is verified with the v1 signature (api/signing.md) before anything else; an unverified
// request is recorded as untrusted and never changes call state.
package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/contract"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Limits (§4.5, §4.12, §6).
const (
	CallbackBodyLimit = 64 << 10
	OfferBodyLimit    = 16 << 10
	MediaReadLimit    = 64 << 10
	MaxHeldOffers     = 8
	MaxMediaSockets   = 8
	HoldGrace         = 2 * time.Second  // a held offer is answered this long after its deadline
	MaxHold           = 30 * time.Second // and never held longer than this
	NonceCacheSize    = 100000
	maxSeenEvents     = 10000 // event ids remembered for de-duplication
)

// MediaServer is what the media endpoint and the offers need from media.Manager.
type MediaServer interface {
	NewStream(mode model.MediaMode, clipID string) (streamURL, sid string)
	Known(sid string) bool
	Serve(ctx context.Context, sid string, conn *websocket.Conn)
}

// Config configures a Handler. PublicURL, Consumer, Secrets and Store are required.
type Config struct {
	PublicURL string   // https://host[:port], as configured (the edge signs this origin)
	Consumer  string   // the portal's consumer id
	Secrets   []string // callback secrets (one, or two while rotating)
	Store     model.Store
	Media     MediaServer                          // nil: every media upgrade is 404 and stream answers carry no URL
	Clock     func() time.Time                     // time.Now when nil
	After     func(time.Duration) <-chan time.Time // time.After when nil (held offers)
	Log       *slog.Logger                         // discarded when nil
	// OnEdgeStarted is called for a verified edge-started callback, once per event id; it
	// must not block. The event is a hint, so it gets no boot id: whoever is told asks
	// GET /v1/health. Nil ignores it (the event is still recorded and answered 204).
	OnEdgeStarted func()
}

// Handler serves the three endpoints. Safe for concurrent use.
type Handler struct {
	cfg     Config
	v       *signing.Verifier
	held    chan struct{}
	sockets atomic.Int32
	stop    chan struct{} // closed by Shutdown: held offers end at once
	stopped sync.Once

	mu        sync.Mutex
	seen      map[string]uint64 // event_id → seq of its first delivery
	seenOrder []string

	offers     map[string]offerAnswer // offer event_id → the decision of its first delivery
	offerOrder []string
}

// offerAnswer is the decision given to an offer, reused for a retry of the same event.
type offerAnswer struct {
	d   model.OfferDecision
	sid string // stream id in d.Body, redacted in the stored answer
}

// New returns a Handler.
func New(cfg Config) *Handler {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	return &Handler{
		cfg: cfg,
		v: &signing.Verifier{
			Consumer: cfg.Consumer,
			Secrets:  cfg.Secrets,
			Nonces:   signing.NewMemoryNonceCache(cfg.Clock, NonceCacheSize),
			Now:      cfg.Clock,
		},
		held:   make(chan struct{}, MaxHeldOffers),
		stop:   make(chan struct{}),
		seen:   map[string]uint64{},
		offers: map[string]offerAnswer{},
	}
}

// Shutdown ends every held offer at once (answered 503, still no answer for the edge), so
// a held offer (up to MaxHold) does not outlast the server's shutdown timeout. Offers held
// afterwards end at once too. Safe to call more than once.
func (h *Handler) Shutdown() {
	h.stopped.Do(func() { close(h.stop) })
}

// verifyURL rebuilds the URL the edge signed: the configured public URL plus the request
// target as received (wss/ws for the media upgrade). The Host header is never used: Caddy
// forwards the target unchanged and the edge signed the exact string it was given.
func (h *Handler) verifyURL(r *http.Request, ws bool) string {
	base := h.cfg.PublicURL
	if ws {
		switch {
		case strings.HasPrefix(base, "https://"):
			base = "wss://" + strings.TrimPrefix(base, "https://")
		case strings.HasPrefix(base, "http://"):
			base = "ws://" + strings.TrimPrefix(base, "http://")
		}
	}
	target := r.RequestURI
	if !strings.HasPrefix(target, "/") {
		target = r.URL.RequestURI()
	}
	return base + target
}

// Label maps a verification result to what the timeline shows (§4.5).
func Label(err error) (model.SigResult, string) {
	switch k := signing.KindOf(err); k {
	case signing.KindOK:
		return model.SigValid, ""
	case signing.KindTimestampOutOfWindow, signing.KindBadTimestamp:
		return model.SigStale, string(k)
	case signing.KindNonceReplayed:
		return model.SigReplayed, string(k)
	case "":
		return model.SigInvalid, "verifier_error"
	default:
		return model.SigInvalid, string(k)
	}
}

var errTooLarge = errors.New("hooks: body too large")

// readBody reads at most limit bytes.
func readBody(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errTooLarge
		}
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errTooLarge
	}
	return b, nil
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_.:+-]{1,64}$`)

// untrustedFields parses call_id and event from an unverified body, best effort, keeping
// only harmless values.
func untrustedFields(body []byte) (callID, event string) {
	var f struct {
		CallID string `json:"call_id"`
		Event  string `json:"event"`
	}
	_ = json.Unmarshal(body, &f)
	if safeID.MatchString(f.CallID) {
		callID = f.CallID
	}
	if safeID.MatchString(f.Event) {
		event = f.Event
	}
	return callID, event
}

// rawJSON returns body redacted, or as a JSON string when it is not JSON.
func rawJSON(body []byte) json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	if json.Valid(body) {
		return model.Redact(body)
	}
	b, _ := json.Marshal(string(model.Redact(body)))
	return b
}

// rejectUnverified records an unverified delivery and answers 401.
func (h *Handler) rejectUnverified(w http.ResponseWriter, r *http.Request, kind model.EventKind, callID, name string,
	body []byte, sig model.SigResult, detail string,
) {
	// The route pattern, never the path: a media path holds the stream id, a secret.
	if name == "" {
		name = r.Pattern
	}
	h.cfg.Store.AppendUnverified(model.Event{
		At: h.cfg.Clock(), CallID: callID, Kind: kind, Name: name,
		Summary: "rejected: signature " + string(sig) + " (" + detail + "); not applied",
		Sig:     sig, SigDetail: detail, HTTPStatus: http.StatusUnauthorized, Raw: rawJSON(body),
	})
	h.cfg.Log.Warn("signed request rejected", "route", r.Pattern, "sig", string(sig), "kind", detail)
	http.Error(w, "signature rejected: "+detail, http.StatusUnauthorized)
}

func violationsOf(err error) []string {
	if err == nil {
		return nil
	}
	var ce *contract.Error
	if !errors.As(err, &ce) {
		return []string{err.Error()}
	}
	out := make([]string, 0, min(len(ce.Violations), 10))
	for _, v := range ce.Violations {
		s := v.Reason
		if v.Location != "" {
			s = v.Location + ": " + s
		}
		out = append(out, s)
		if len(out) == 10 {
			break
		}
	}
	if len(out) == 0 {
		out = append(out, ce.Error())
	}
	return out
}

// claim records eventID as delivered; for an event already delivered it returns false and
// the seq of the first delivery (0 while that one is still being applied).
func (h *Handler) claim(eventID string) (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if seq, ok := h.seen[eventID]; ok {
		return seq, false
	}
	if len(h.seenOrder) >= maxSeenEvents {
		delete(h.seen, h.seenOrder[0])
		h.seenOrder = h.seenOrder[1:]
	}
	h.seen[eventID] = 0
	h.seenOrder = append(h.seenOrder, eventID)
	return 0, true
}

func (h *Handler) setSeq(eventID string, seq uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.seen[eventID]; ok {
		h.seen[eventID] = seq
	}
}

// offerDecision returns the decision already given to the offer event eventID, or decides
// with decide and remembers it (bounded): a retry of an offer (same X-Gossip-Event-Id after
// a connection failure) gets the same answer, never a second media stream. retry is true
// when the decision was reused.
func (h *Handler) offerDecision(eventID string, decide func() offerAnswer) (a offerAnswer, retry bool) {
	if eventID == "" {
		return decide(), false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if a, ok := h.offers[eventID]; ok {
		return a, true
	}
	a = decide() // cheap: no I/O, so it may run under the lock
	if len(h.offerOrder) >= maxSeenEvents {
		delete(h.offers, h.offerOrder[0])
		h.offerOrder = h.offerOrder[1:]
	}
	h.offers[eventID] = a
	h.offerOrder = append(h.offerOrder, eventID)
	return a, false
}
