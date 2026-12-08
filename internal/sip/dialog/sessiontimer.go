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
	// RFC 4028 §10: BYE at expiry − min(32 s, SE/3) without a refresh.
	d.arm(tSessionExpiry, iv-min(32*time.Second, iv/3))
	if d.sess.weRefresh {
		d.arm(tRefresh, iv/2)
	} else {
		d.disarm(tRefresh)
		d.disarm(tRefreshRetry)
	}
}

// refreshedBy applies a session refresh from the trunk (a re-INVITE or
// UPDATE we answer 2xx): RFC 4028 §9. With Session-Expires the trunk sets
// the interval and the refresher (uac means the trunk itself; none means we
// choose the trunk), and our 2xx confirms both with Require: timer. Without
// it the request still counts as a refresh of the current interval.
func (d *dialog) refreshedBy(se sip.SessionExpires, hasSE bool, res *siplib.Response) {
	if hasSE {
		r := se.Refresher
		if r == "" {
			r = "uac"
		}
		d.sess.active = true
		d.sess.interval = time.Duration(se.Delta) * time.Second
		d.sess.weRefresh = r == "uas"
		res.AppendHeader(siplib.NewHeader(sip.HeaderRequire, "timer"))
		res.AppendHeader(siplib.NewHeader(sip.HeaderSessionExpires, sip.SessionExpires{Delta: se.Delta, Refresher: r}.String()))
	}
	d.restartSessionTimer()
}

func (d *dialog) onSessionExpiry() {
	if d.terminal || !d.confirmed {
		return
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
			// RFC 3261 §14.1: we own the Call-ID, so wait 2.1–4 s.
			d.sess.tried491 = true
			d.pendingOut = nil
			d.disarm(tRefreshGuard)
			d.count(CountGlare)
			d.arm(tRefreshRetry, backoff491())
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

// backoff491 is a random delay in [2.1 s, 4 s).
func backoff491() time.Duration {
	var b [8]byte
	_, _ = rand.Read(b[:])
	span := uint64(1900 * time.Millisecond)
	return 2100*time.Millisecond + time.Duration(binary.BigEndian.Uint64(b[:])%span)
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
