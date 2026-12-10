package hooks

import (
	"net/http"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// Media serves GET /gossip/media/{sid}: an unknown stream id is 404 and a bad signature
// 401, both before the upgrade (the edge reports stream_unavailable); then the socket is
// handed to the media sessions (§4.5).
func (h *Handler) Media(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if h.cfg.Media == nil || !h.cfg.Media.Known(sid) {
		http.NotFound(w, r)
		return
	}
	err := h.v.Verify(r.Header, http.MethodGet, h.verifyURL(r, true), nil)
	sig, detail := Label(err)
	if err != nil { // guard:M16
		callID := r.Header.Get("X-Gossip-Call-Id")
		if !safeID.MatchString(callID) {
			callID = ""
		}
		h.rejectUnverified(w, r, model.EventWS, callID, "media upgrade", nil, sig, detail)
		return
	}
	if h.sockets.Add(1) > MaxMediaSockets {
		h.sockets.Add(-1)
		http.Error(w, "too many media sockets", http.StatusServiceUnavailable)
		return
	}
	defer h.sockets.Add(-1)
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{media.Subprotocol}})
	if err != nil {
		return // Accept has answered
	}
	conn.SetReadLimit(MediaReadLimit)
	h.cfg.Media.Serve(r.Context(), sid, conn)
}
