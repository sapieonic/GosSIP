package session

import (
	"time"

	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/urlpolicy"
)

// Media socket reconnect (ADR 0027). When the socket drops mid-call (anything but the
// edge's own stop), the bridge keeps the trunk leg running and reports the loss; the call
// redials the same stream_url (a freshly signed upgrade) at once, then after 0.25 s, 0.5 s,
// 1 s and every 2 s, until a socket opens or StreamReconnectWindow passes. A new socket
// gets a resumed start and the bridge carries on; a window that passes ends the call
// completed/stream_lost. A call reconnects at most StreamReconnectMax times; the next drop
// ends it at once.

// Redial back-off bounds.
const (
	redialFirstDelay = 250 * time.Millisecond
	redialMaxDelay   = 2 * time.Second
)

// redialDelay is the wait before the next dial after n failed dials (n >= 1).
func redialDelay(n int) time.Duration {
	d := redialFirstDelay
	for i := 1; i < n && d < redialMaxDelay; i++ {
		d *= 2
	}
	return min(d, redialMaxDelay)
}

// lostSockets is the bridge's loss channel while it runs (nil otherwise: never ready).
func (c *call) lostSockets() <-chan error {
	if !c.bridgeOn || c.bridge == nil {
		return nil
	}
	return c.bridge.Lost()
}

// onStreamLost handles a socket the bridge lost while bridging on.
func (c *call) onStreamLost(err error) {
	if c.decided || c.mediaStopped || c.reconnecting {
		return
	}
	c.sock = nil // finished; the ws.Conn released itself
	if c.endOnPanic(err) {
		return // the socket failed after a panic in it: no reconnect
	}
	c.lostStreamID = c.streamID
	if c.reconnects >= c.m.cfg.StreamReconnectMax {
		c.log.Info("media socket lost; reconnect limit reached", "reconnects", c.reconnects, "error", redactErr(err))
		c.applyLocal(EndStreamLost)
		return
	}
	c.reconnects++
	c.reconnecting = true
	c.redials = 0
	c.reconnectTimer = c.after(c.m.cfg.StreamReconnectWindow, timerReconnectWindow)
	c.log.Info("media socket lost; reconnecting", "stream_id", c.lostStreamID, "reconnect", c.reconnects,
		"window", c.m.cfg.StreamReconnectWindow, "error", redactErr(err))
	c.dialSocket()
}

// onRedial handles the outcome of a dial made while reconnecting.
func (c *call) onRedial(r socketResult) {
	if c.decided || c.mediaStopped {
		if r.err == nil {
			c.stopSocket(r.sock)
		}
		return
	}
	if c.endOnPanic(r.err) {
		return
	}
	if r.err != nil {
		c.redials++
		d := redialDelay(c.redials)
		c.log.Debug("media socket redial failed", "stream_url", urlpolicy.Redact(c.req.StreamURL),
			"attempt", c.redials, "retry_in", d, "error", redactErr(r.err))
		c.redialTimer = c.after(d, timerRedial)
		return
	}
	id := newStreamID()
	start := c.startFrame(id)
	start.Resumed, start.PreviousStreamID = true, c.lostStreamID
	c.sock = r.sock
	if err := c.bridge.Resume(r.sock, start); err != nil {
		// Not possible: one resume per loss. Give up on the stream.
		c.log.Error("resuming the media bridge", "error", err)
		c.stopReconnect()
		c.applyLocal(EndStreamLost)
		return
	}
	c.stopReconnect()
	c.streamID = id
	c.m.d.Metrics.MediaWSReconnect(string(c.cons.ID), telemetry.ReconnectOK)
	c.log.Info("media socket reconnected", "stream_id", id, "previous_stream_id", c.lostStreamID,
		"reconnect", c.reconnects, "failed_dials", c.redials)
}

// onReconnectWindow ends the call when the reconnect window passes without a socket.
func (c *call) onReconnectWindow() {
	c.reconnectTimer = nil
	if !c.reconnecting || c.decided || c.mediaStopped {
		return
	}
	c.m.d.Metrics.MediaWSReconnect(string(c.cons.ID), telemetry.ReconnectFailed)
	c.log.Info("media socket not reconnected within the window", "window", c.m.cfg.StreamReconnectWindow,
		"failed_dials", c.redials)
	c.applyLocal(EndStreamLost)
}

// stopReconnect ends a reconnect in progress: its timers stop. A dial still in flight is
// collected by the actor loop or finishResources.
func (c *call) stopReconnect() {
	c.reconnecting = false
	stopTimer(&c.reconnectTimer)
	stopTimer(&c.redialTimer)
}
