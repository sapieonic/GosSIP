package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
	"github.com/sapieonic/gossip/test/simtrunk/plan"
)

const (
	maxBody      = 4 << 10
	maxCallsList = 200
	maxByeAfterS = 3600
	maxPattern   = 160 // bytes, one 20 ms G.711 frame
	sipTimeout   = 10 * time.Second
)

var (
	numberRe = regexp.MustCompile(`^\+?[0-9]{3,20}$`)
	dtmfRe   = regexp.MustCompile(`^[0-9*#A-D]{0,32}$`)
)

// hook is the loopback HTTP API that drives the trunk (package documentation).
type hook struct {
	trunk  *simtrunk.Trunk
	target string
	host   string // the listener's ip:port; any other Host header is refused
	log    *slog.Logger
}

// DialRequest is the body of POST /dial.
type DialRequest struct {
	To   string `json:"to"`
	From string `json:"from,omitempty"`
	// ByeAfterS hangs up this many seconds after the answer (0: the call stays up).
	ByeAfterS int `json:"bye_after_s,omitempty"`
	// DTMF is sent as RFC 4733 digits from 1 s after the answer, 300 ms apart.
	DTMF string `json:"dtmf,omitempty"`
	// Transport is "udp" (default) or "tcp".
	Transport string `json:"transport,omitempty"`
	// Media is what the trunk sends once answered: "tone" (default), "echo", "silence" or
	// "pattern".
	Media string `json:"media,omitempty"`
	// Pattern is the hex of the G.711 bytes that media "pattern" sends, cycled (1 to 160
	// bytes).
	Pattern string `json:"pattern,omitempty"`
}

// PatternRequest is the body of POST /calls/{id}/pattern.
type PatternRequest struct {
	// Pattern is the hex of the G.711 bytes the call sends from now on, cycled (1 to 160
	// bytes).
	Pattern string `json:"pattern"`
}

// DialResponse is the answer to POST /dial.
type DialResponse struct {
	Call string `json:"call"`
}

// ByeRequest is the optional body of POST /calls/{id}/bye.
type ByeRequest struct {
	Q850 int `json:"q850,omitempty"`
}

// RTPView is a call's RTP counters.
type RTPView struct {
	PacketsSent int `json:"packets_sent"`
	PacketsRecv int `json:"packets_recv"`
	BytesRecv   int `json:"bytes_recv"`
	DTMFSent    int `json:"dtmf_sent"`
	// LastAudio is the hex of the payload of the last captured audio packet (static
	// payload type) the trunk received, so a test can see what came back, not only how
	// much. The trunk captures the first 500 packets of a call (about 10 s of audio), so
	// it stops changing after that.
	LastAudio string `json:"last_audio,omitempty"`
}

// CallView is one call in GET /calls.
type CallView struct {
	ID string `json:"id"`
	// Direction is the trunk's view: "outgoing" for calls it placed (inbound calls for the
	// edge, POST /dial), "incoming" for calls it received from the edge.
	Direction    string     `json:"direction"`
	Script       string     `json:"script,omitempty"`
	From         string     `json:"from"`
	To           string     `json:"to"`
	Transport    string     `json:"transport"`
	State        string     `json:"state"` // calling, ringing, answered, ended
	Provisionals []int      `json:"provisionals"`
	FinalCode    int        `json:"final_code"`
	Answered     bool       `json:"answered"`
	AnsweredAt   *time.Time `json:"answered_at,omitempty"`
	Canceled     bool       `json:"canceled"`
	Ended        bool       `json:"ended"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
	EndedBy      string     `json:"ended_by,omitempty"` // "trunk" or "peer"
	EndReason    string     `json:"end_reason,omitempty"`
	ByeStatus    int        `json:"bye_status,omitempty"`
	RTP          RTPView    `json:"rtp"`
	Errors       []string   `json:"errors,omitempty"`
}

// ErrorResponse is the body of every 4xx and 5xx answer.
type ErrorResponse struct {
	Error string `json:"error"`
}

func (h *hook) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /dial", h.dial)
	mux.HandleFunc("POST /calls/{id}/bye", h.bye)
	mux.HandleFunc("POST /calls/{id}/cancel", h.cancel)
	mux.HandleFunc("POST /calls/{id}/pattern", h.pattern)
	mux.HandleFunc("GET /calls", h.calls)
	mux.HandleFunc("GET /calls/{id}", h.call)
	return h.guard(mux)
}

// guard refuses anything that looks like a browser, or a request for another host (DNS
// rebinding), and POSTs that are not JSON (which a cross-site form cannot send without a
// CORS preflight).
func (h *hook) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "":
			writeError(w, http.StatusForbidden, "browser requests are refused")
			return
		case r.Host != h.host:
			writeError(w, http.StatusForbidden, "unexpected Host")
			return
		case r.Method == http.MethodPost:
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next.ServeHTTP(w, r)
	})
}

func (h *hook) dial(w http.ResponseWriter, r *http.Request) {
	var req DialRequest
	if err := decode(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.From == "" {
		req.From = plan.InboundCaller
	}
	transport := strings.ToUpper(req.Transport)
	if transport == "" {
		transport = "UDP"
	}
	var mode simtrunk.MediaMode
	switch req.Media {
	case "", "tone":
		mode = simtrunk.MediaTone
	case "echo":
		mode = simtrunk.MediaEcho
	case "silence":
		mode = simtrunk.MediaSilence
	case "pattern":
		mode = simtrunk.MediaPattern
	default:
		writeError(w, http.StatusBadRequest, "media must be tone, echo, silence or pattern")
		return
	}
	var pattern []byte
	if mode == simtrunk.MediaPattern || req.Pattern != "" {
		var err error
		if pattern, err = parsePattern(req.Pattern); err != nil || mode != simtrunk.MediaPattern {
			writeError(w, http.StatusBadRequest, "pattern goes with media pattern only, as 1 to 160 bytes of hex")
			return
		}
	}
	switch {
	case !numberRe.MatchString(req.To):
		writeError(w, http.StatusBadRequest, "to must be a number (digits, optional leading +)")
		return
	case !numberRe.MatchString(req.From):
		writeError(w, http.StatusBadRequest, "from must be a number (digits, optional leading +)")
		return
	case req.ByeAfterS < 0 || req.ByeAfterS > maxByeAfterS:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("bye_after_s must be 0 to %d", maxByeAfterS))
		return
	case !dtmfRe.MatchString(req.DTMF):
		writeError(w, http.StatusBadRequest, "dtmf must be at most 32 of 0-9 * # A-D")
		return
	case transport != "UDP" && transport != "TCP":
		writeError(w, http.StatusBadRequest, "transport must be udp or tcp")
		return
	}
	script := simtrunk.Script{
		Name:     "hook-dial",
		Media:    simtrunk.Media{Mode: mode, Pattern: pattern},
		ByeAfter: time.Duration(req.ByeAfterS) * time.Second,
		ByeQ850:  16,
	}
	for i, d := range req.DTMF {
		script.Media.DTMF = append(script.Media.DTMF, simtrunk.DTMF{Digit: d, At: time.Second + time.Duration(i)*300*time.Millisecond})
	}
	ctx, cancel := context.WithTimeout(r.Context(), sipTimeout)
	defer cancel()
	c, err := h.trunk.Dial(ctx, simtrunk.DialOptions{
		Target: h.target, Transport: transport, To: req.To, From: req.From, Script: script,
	})
	if err != nil {
		h.log.Warn("hook dial failed", "to", req.To, "err", err)
		writeError(w, http.StatusBadGateway, "dial: "+err.Error())
		return
	}
	h.log.Info("hook dial", "call", c.ID, "to", req.To, "from", req.From, "target", h.target)
	writeJSON(w, http.StatusOK, DialResponse{Call: c.ID})
}

func (h *hook) bye(w http.ResponseWriter, r *http.Request) {
	c := h.find(w, r)
	if c == nil {
		return
	}
	var req ByeRequest
	if err := decode(r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Q850 < 0 || req.Q850 > 127 {
		writeError(w, http.StatusBadRequest, "q850 must be 0 to 127")
		return
	}
	if st := c.State(); !st.Answered || st.Ended {
		writeError(w, http.StatusConflict, "call is not answered or has ended")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sipTimeout)
	defer cancel()
	if err := c.Bye(ctx, req.Q850); err != nil {
		writeError(w, http.StatusBadGateway, "bye: "+err.Error())
		return
	}
	h.log.Info("hook bye", "call", c.ID)
	writeJSON(w, http.StatusOK, view(c))
}

func (h *hook) cancel(w http.ResponseWriter, r *http.Request) {
	c := h.find(w, r)
	if c == nil {
		return
	}
	if c.Direction != simtrunk.Outgoing {
		writeError(w, http.StatusConflict, "only calls placed with POST /dial can be cancelled")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sipTimeout)
	defer cancel()
	if err := c.Cancel(ctx); err != nil {
		writeError(w, http.StatusConflict, "cancel: "+err.Error())
		return
	}
	h.log.Info("hook cancel", "call", c.ID)
	writeJSON(w, http.StatusOK, view(c))
}

// pattern switches a live call's RTP to a cycled byte pattern (simtrunk Call.SetPattern).
func (h *hook) pattern(w http.ResponseWriter, r *http.Request) {
	c := h.find(w, r)
	if c == nil {
		return
	}
	var req PatternRequest
	if err := decode(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := parsePattern(req.Pattern)
	if err != nil {
		writeError(w, http.StatusBadRequest, "pattern must be 1 to 160 bytes of hex")
		return
	}
	if st := c.State(); st.Ended {
		writeError(w, http.StatusConflict, "call has ended")
		return
	}
	if err := c.SetPattern(p); err != nil {
		writeError(w, http.StatusConflict, "pattern: "+err.Error())
		return
	}
	h.log.Info("hook pattern", "call", c.ID, "bytes", len(p))
	writeJSON(w, http.StatusOK, view(c))
}

func parsePattern(s string) ([]byte, error) {
	if s == "" || len(s) > 2*maxPattern {
		return nil, errors.New("pattern length")
	}
	return hex.DecodeString(s)
}

func (h *hook) calls(w http.ResponseWriter, _ *http.Request) {
	all := h.trunk.Calls()
	if len(all) > maxCallsList {
		all = all[len(all)-maxCallsList:]
	}
	out := make([]CallView, 0, len(all))
	for _, c := range all {
		out = append(out, view(c))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *hook) call(w http.ResponseWriter, r *http.Request) {
	if c := h.find(w, r); c != nil {
		writeJSON(w, http.StatusOK, view(c))
	}
}

func (h *hook) find(w http.ResponseWriter, r *http.Request) *simtrunk.Call {
	c := h.trunk.Call(r.PathValue("id"))
	if c == nil {
		writeError(w, http.StatusNotFound, "no such call")
	}
	return c
}

func view(c *simtrunk.Call) CallView {
	st := c.State()
	rtp, captured := c.RTP()
	v := CallView{
		ID: st.ID, Script: st.Script, From: st.From, To: st.To, Transport: st.Transport,
		Provisionals: st.Provisionals, FinalCode: st.FinalCode, Answered: st.Answered,
		Canceled: st.Canceled, Ended: st.Ended, EndedBy: st.EndedBy, EndReason: st.EndReason,
		ByeStatus: st.ByeStatus, Errors: st.Errors,
		RTP: RTPView{PacketsSent: rtp.PacketsSent, PacketsRecv: rtp.PacketsRecv, BytesRecv: rtp.BytesRecv, DTMFSent: rtp.DTMFSent},
	}
	// Static payload types (below 96) are audio; RFC 4733 events use a dynamic one.
	for i := len(captured) - 1; i >= 0; i-- {
		if captured[i].Header.PayloadType < 96 {
			v.RTP.LastAudio = hex.EncodeToString(captured[i].Payload)
			break
		}
	}
	if v.Provisionals == nil {
		v.Provisionals = []int{}
	}
	v.Direction = "incoming"
	if st.Direction == simtrunk.Outgoing {
		v.Direction = "outgoing"
	}
	if !st.AnsweredAt.IsZero() {
		v.AnsweredAt = new(st.AnsweredAt.UTC())
	}
	if !st.EndedAt.IsZero() {
		v.EndedAt = new(st.EndedAt.UTC())
	}
	switch {
	case st.Ended || st.FinalCode >= 300:
		v.State = "ended"
	case st.Answered:
		v.State = "answered"
	case ringing(st.Provisionals):
		v.State = "ringing"
	default:
		v.State = "calling"
	}
	return v
}

// ringing reports a provisional response other than 100 Trying.
func ringing(codes []int) bool {
	for _, c := range codes {
		if c > 100 {
			return true
		}
	}
	return false
}

// decode reads a JSON body into v; with optional, an empty body leaves v as it is.
func decode(r *http.Request, v any, optional bool) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if optional && errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("body: %w", err)
	}
	if dec.More() {
		return errors.New("body: trailing data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg})
}
