package dialog

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strconv"
	"time"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/sip"
)

// sessionTimer is the RFC 4028 state of a confirmed dialog (ADR 0024).
type sessionTimer struct {
	active    bool
	interval  time.Duration
	weRefresh bool
	minSE     int // Min-SE we send in our refreshes (raised by a 422)
	tried491  bool
	tried422  bool
}

// pendingRefresh is our refresh request (UPDATE or re-INVITE) in progress.
type pendingRefresh struct {
	method siplib.RequestMethod
	seq    uint32
	req    *siplib.Request
	tx     siplib.ClientTransaction
}

// setupSessionTimer reads the Session-Expires of the 2xx to our INVITE. No
// header: no timer (the no-RTP timeout and max_duration cover dead calls).
// refresher=uac, or no refresher at all, makes us the refresher (RFC 4028
// §7.2); refresher=uas keeps us the refreshed side we asked to be.
func (d *dialog) setupSessionTimer(res *siplib.Response) {
	d.sess.minSE = d.uac.minSE
	se, ok, err := sip.SessionExpiresFromMessage(res)
	if err != nil || !ok || se.Delta <= 0 {
		return
	}
	d.sess.active = true
	d.sess.interval = time.Duration(se.Delta) * time.Second
	d.sess.weRefresh = se.Refresher != "uas"
	d.restartSessionTimer()
}

// restartSessionTimer re-arms expiry (and our refresh) from now.
func (d *dialog) restartSessionTimer() {
	if !d.sess.active || d.terminal {
		return
	}
	iv := d.sess.interval
	if d.sess.weRefresh {
		// RFC 4028 §10: the refresher's deadline is the full interval; its
		// refresh, sent at SE/2, ends the call itself if it fails.
		d.arm(tSessionExpiry, iv)
		d.arm(tRefresh, iv/2)
	} else {
		// The refreshed side sends BYE at expiry − min(32 s, SE/3), so it
		// does not race a refresh in flight (§10).
		d.arm(tSessionExpiry, iv-min(32*time.Second, iv/3))
		d.disarm(tRefresh)
		d.disarm(tRefreshRetry)
	}
}

// refreshedBy applies a session refresh from the trunk (a re-INVITE or
// UPDATE we answer 2xx) with the rules of the initial INVITE (RFC 4028 §9,
// sessionTimerAnswer). Without Session-Expires a running timer is kept
// and echoed in our 2xx, which would otherwise turn it off at the trunk
// (§7.4): its interval (at least the request's Min-SE) and refresher.
func (d *dialog) refreshedBy(req *siplib.Request, res *siplib.Response) {
	var cur sip.SessionExpires
	if d.sess.active {
		cur = sip.SessionExpires{Delta: int(d.sess.interval / time.Second), Refresher: "uac"}
		if d.sess.weRefresh {
			cur.Refresher = "uas"
		}
		if n, ok, _ := sip.MinSEFromMessage(req); ok && n > cur.Delta {
			cur.Delta = n
		}
	}
	d.uasSessionTimer(req, res, cur)
	d.restartSessionTimer()
}

// uasSessionTimer answers the RFC 4028 part of req, the initial INVITE or
// a refresh from the trunk, in our 2xx res (§9): the request's
// Session-Expires, else fallback (none when its Delta is 0). The refresher
// is the one named, uac by default, and always us (uas) when the trunk
// does not support timers: then a proxy inserted the header, and our 2xx
// carries no Require: timer.
func (d *dialog) uasSessionTimer(req *siplib.Request, res *siplib.Response, fallback sip.SessionExpires) {
	se, hasSE, _ := sip.SessionExpiresFromMessage(req)
	if !hasSE {
		if fallback.Delta <= 0 {
			return
		}
		se = fallback
	}
	supports := peerSupportsTimer(req)
	switch {
	case !supports:
		se.Refresher = "uas"
	case se.Refresher == "":
		se.Refresher = "uac"
	}
	d.sess.active = true
	d.sess.interval = secs(se.Delta)
	d.sess.weRefresh = se.Refresher == "uas"
	if supports {
		res.AppendHeader(siplib.NewHeader(sip.HeaderRequire, "timer"))
	}
	res.AppendHeader(siplib.NewHeader(sip.HeaderSessionExpires, se.String()))
}

// peerSupportsTimer reports whether req lists timer in Supported or
// Require.
func peerSupportsTimer(req *siplib.Request) bool {
	return sip.HasOptionTag(req, sip.HeaderSupported, "timer") || sip.HasOptionTag(req, sip.HeaderRequire, "timer")
}

func (d *dialog) onSessionExpiry() {
	if d.terminal || !d.confirmed {
		return
	}
	if p := d.pendingOut; p != nil {
		// Our refresh is still outstanding (a challenge restarted its
		// guard): drop it, so a late 2xx is not ACKed after our BYE.
		d.pendingOut = nil
		d.disarm(tRefreshGuard)
		if p.tx != nil {
			go p.tx.Terminate()
		}
	}
	d.count(CountSessionExpired)
	d.log.Info("session timer expired", "interval", d.sess.interval)
	d.sendBye(sip.Q850Reason(16, "session_expired"))
	d.end(SessionExpired{})
}

// sendRefresh refreshes the session ourselves (the trunk made us the
// refresher, ADR 0024): UPDATE without a body when the trunk allows UPDATE,
// else a re-INVITE with our unchanged SDP.
func (d *dialog) sendRefresh() {
	if d.terminal || d.userBye || !d.sess.active || !d.sess.weRefresh || d.pendingOut != nil || d.leg == nil {
		return
	}
	if d.pendingIn != nil {
		// The trunk's own re-INVITE is completing: it refreshed the session.
		return
	}
	method := siplib.UPDATE
	if !d.peerUpdate {
		method = siplib.INVITE
	}
	req := d.newRequestOn(d.leg, method)
	req.AppendHeader(d.contact.Clone())
	req.AppendHeader(siplib.NewHeader("Allow", sip.AllowHeaderValue))
	req.AppendHeader(siplib.NewHeader(sip.HeaderSupported, sip.SupportedHeaderValue))
	secs := int(d.sess.interval / time.Second)
	req.AppendHeader(siplib.NewHeader(sip.HeaderSessionExpires, sip.SessionExpires{Delta: secs, Refresher: "uac"}.String()))
	req.AppendHeader(siplib.NewHeader(sip.HeaderMinSE, strconv.Itoa(max(d.sess.minSE, d.l.cfg.MinSE))))
	if method == siplib.INVITE {
		ct := siplib.ContentTypeHeader(contentTypeSDP)
		req.AppendHeader(&ct)
		req.SetBody(d.media.Current())
	}
	d.pendingOut = &pendingRefresh{method: method, seq: d.localCSeq, req: req.Clone()}
	d.arm(tRefreshGuard, 64*d.l.cfg.T1)
	d.startTx(kindRefresh, req)
}

func (d *dialog) onRefreshResponse(m txResponse) {
	p := d.pendingOut
	res := m.res
	if res.StatusCode < 200 || p == nil {
		return
	}
	if m.req != nil && d.onAuthChallenge(m) {
		d.arm(tRefreshGuard, 64*d.l.cfg.T1)
		return
	}
	if res.IsSuccess() {
		d.pendingOut = nil
		d.disarm(tRefreshGuard)
		d.sess.tried491, d.sess.tried422 = false, false
		d.refreshTarget(res)
		if p.method == siplib.INVITE {
			lg := *d.leg
			ack := d.buildAck2xx(&lg, p.seq, p.req)
			d.acks[ackKey{p.seq, toTag(res)}] = ack
			d.writeReq(ack)
			if hasSDP(res) {
				if neg, err := d.media.ApplyAnswer(res.Body()); err == nil {
					d.emit(MediaUpdate{Method: string(siplib.INVITE), Negotiated: neg})
				}
			}
		}
		if se, ok, err := sip.SessionExpiresFromMessage(res); err == nil && ok && se.Delta > 0 {
			d.sess.interval = time.Duration(se.Delta) * time.Second
			d.sess.weRefresh = se.Refresher != "uas"
		}
		d.restartSessionTimer()
		return
	}
	switch res.StatusCode {
	case 491:
		if !d.sess.tried491 {
			d.sess.tried491 = true
			d.pendingOut = nil
			d.disarm(tRefreshGuard)
			d.count(CountGlare)
			d.arm(tRefreshRetry, backoff491(d.uac != nil))
			return
		}
	case 422:
		if n, ok, _ := sip.MinSEFromMessage(res); ok && !d.sess.tried422 && n <= d.l.cfg.MaxMinSE {
			d.sess.tried422 = true
			d.sess.minSE = n
			if iv := time.Duration(n) * time.Second; iv > d.sess.interval {
				d.sess.interval = iv
			}
			d.pendingOut = nil
			d.disarm(tRefreshGuard)
			d.count(CountIntervalRetry)
			d.sendRefresh()
			return
		}
	}
	d.refreshFailed(res.StatusCode, nil)
}

// backoff491 is the random wait before retrying a request answered 491
// (RFC 3261 §14.1): [2.1 s, 4 s) when we own the Call-ID (we sent the
// INVITE), [0, 2 s) otherwise.
func backoff491(ownCallID bool) time.Duration {
	var b [8]byte
	_, _ = rand.Read(b[:])
	n := binary.BigEndian.Uint64(b[:])
	if ownCallID {
		return 2100*time.Millisecond + time.Duration(n%uint64(1900*time.Millisecond))
	}
	return time.Duration(n % uint64(2*time.Second))
}

func (d *dialog) onRefreshTimeout() {
	p := d.pendingOut
	if p == nil {
		return
	}
	if p.tx != nil {
		go p.tx.Terminate()
	}
	d.refreshFailed(0, ErrTimeout)
}

// refreshFailed ends the call when our refresh failed (ADR 0024): BYE
// (not after 481: the dialog is gone at the trunk) and SessionExpired.
func (d *dialog) refreshFailed(code int, err error) {
	if d.pendingOut == nil || d.terminal {
		return
	}
	d.pendingOut = nil
	d.disarm(tRefreshGuard)
	d.count(CountSessionExpired)
	if err == nil {
		err = fmt.Errorf("refresh answered %d", code)
	}
	d.log.Info("session refresh failed", "code", code, "error", err)
	if code != 481 {
		d.sendBye(sip.Q850Reason(16, "session_expired"))
	}
	d.end(SessionExpired{Err: err})
}

func secs(n int) time.Duration { return time.Duration(n) * time.Second }
