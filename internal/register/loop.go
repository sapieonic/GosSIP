package register

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// errBindingRemoved is the error of a 2xx that granted expires=0.
var errBindingRemoved = errors.New("registrar granted expires 0: binding removed")

// max423 is how many 423 answers in a row are followed at once with the
// registrar's Min-Expires before they count as failures.
const max423 = 3

// loop keeps one trunk generation registered.
type loop struct {
	m       *Manager
	binding *Binding
	cancel  context.CancelFunc // stops run
	done    chan struct{}      // closed when run has returned (after unregistering)

	// Owned by run.
	st      trunks.Registration
	expires time.Duration // requested expiry
}

func newLoop(m *Manager, t trunks.Target, cancel context.CancelFunc) *loop {
	return &loop{
		m:       m,
		binding: NewBinding(t),
		cancel:  cancel,
		done:    make(chan struct{}),
		st:      trunks.Registration{State: trunks.RegistrationRegistering},
		expires: min(t.Register.Expires, MaxExpires),
	}
}

func (l *loop) stop() { l.cancel() }

func (l *loop) target() trunks.Target { return l.binding.Target }

// run registers until the loop is stopped, then removes the binding. prev,
// when not nil, is the previous generation's loop: wait for it to finish
// unregistering first.
func (l *loop) run(ctx context.Context, prev <-chan struct{}, startDelay time.Duration) {
	defer l.m.wg.Done()
	defer close(l.done)
	defer core.Contain(l.m.log, core.ComponentRegister, "panic in a REGISTER loop") // audit DOS-7
	if prev != nil {
		select {
		case <-prev:
		case <-ctx.Done():
			return
		}
	}
	t := l.target()
	log := l.m.log.With("consumer", t.Key.Consumer, "trunk", t.Key.ID)
	next := startDelay
	n423 := 0
	for l.wait(ctx, next) {
		res := l.send(ctx)
		if ctx.Err() != nil {
			break // stopped while sending: the outcome no longer matters
		}
		now := l.m.cfg.Clock.Now()
		l.st.LastSIPStatus = res.Status
		if res.OK() && res.Granted <= 0 {
			// expires=0 removes the binding (RFC 3261 §10.2.4): nothing is
			// registered, so retry as after any other refusal.
			res.Err = errBindingRemoved
		}
		switch {
		case res.OK() && res.Err == nil:
			if l.st.State != trunks.RegistrationRegistered {
				log.Info("registered", "granted", res.Granted, "status", res.Status)
			}
			l.st = trunks.Registration{
				State:         trunks.RegistrationRegistered,
				ExpiresAt:     now.Add(res.Granted),
				LastSIPStatus: res.Status,
			}
			n423 = 0
			next = RefreshDelay(res.Granted)
		case res.Status == 423 && res.MinExpires > l.expires && n423 < max423:
			n423++
			log.Info("registrar wants a longer expiry", "min_expires", res.MinExpires)
			l.expires = min(res.MinExpires, MaxExpires)
			l.st.LastError = fmt.Sprintf("423 Interval Too Brief: retrying with expires %d", int(l.expires/time.Second))
			next = 0
		default:
			n423 = 0
			next = l.failed(res, now)
			log.Warn("REGISTER failed", "status", res.Status, "error", l.st.LastError,
				"failures", l.st.Failures, "retry_in", next)
		}
		l.report()
	}
	l.unregister(ctx)
}

// failed records a failed attempt and returns the wait before the next.
func (l *loop) failed(res Result, now time.Time) time.Duration {
	reason := FailureRejected
	switch {
	case res.AuthFailed:
		reason = FailureAuth
	case res.Timeout:
		reason = FailureTimeout
	case res.Status == 0:
		reason = FailureError
	}
	if l.m.cfg.OnFailure != nil {
		l.m.cfg.OnFailure(l.target().Key, reason)
	}
	l.st.Failures++
	l.st.LastError = errorText(res)
	// A binding that has not expired yet still routes calls: keep showing
	// it as registered until it expires (see wait).
	if l.st.State != trunks.RegistrationRegistered || !now.Before(l.st.ExpiresAt) {
		l.st.State = trunks.RegistrationFailed
		l.st.ExpiresAt = time.Time{}
	}
	switch {
	case res.RetryAfter > 0:
		return clampRetryAfter(res.RetryAfter)
	case res.AuthFailed:
		return l.m.cfg.AuthRetry
	}
	return Backoff(l.st.Failures, l.m.cfg.BackoffBase, l.m.cfg.BackoffMax, l.m.cfg.Rand())
}

func errorText(res Result) string {
	s := ""
	switch {
	case res.Err != nil && res.Status != 0:
		s = fmt.Sprintf("%d: %v", res.Status, res.Err)
	case res.Err != nil:
		s = res.Err.Error()
	default:
		s = fmt.Sprintf("registrar answered %d", res.Status)
	}
	if len(s) > 256 { // TrunkRegistrationStatus.last_error maxLength
		s = s[:256]
	}
	return s
}

// wait sleeps for d. When a registered binding expires first (refreshes
// kept failing), the state turns failed at the expiry and the wait goes on.
// It reports false when the loop was stopped.
func (l *loop) wait(ctx context.Context, d time.Duration) bool {
	clock := l.m.cfg.Clock
	sendAt := clock.Now().Add(d)
	for {
		now := clock.Now()
		left := sendAt.Sub(now)
		expiring := l.st.State == trunks.RegistrationRegistered && l.st.ExpiresAt.Before(sendAt)
		if expiring {
			left = l.st.ExpiresAt.Sub(now)
		}
		if left <= 0 && !expiring {
			return ctx.Err() == nil
		}
		if left > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-clock.After(left):
			}
		}
		if expiring && !clock.Now().Before(l.st.ExpiresAt) {
			l.st.State = trunks.RegistrationFailed
			l.st.ExpiresAt = time.Time{}
			if l.st.LastError == "" {
				l.st.LastError = "registration expired"
			}
			l.report()
		}
	}
}

func (l *loop) report() {
	t := l.target()
	l.m.cfg.Registry.SetRegistration(t.Key, t.Generation, l.st)
}

// unregister removes our binding with Expires: 0 when it may still be
// active. Best effort: the outcome is only logged.
func (l *loop) unregister(ctx context.Context) {
	if l.st.State != trunks.RegistrationRegistered || !l.m.cfg.Clock.Now().Before(l.st.ExpiresAt) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.m.cfg.UnregisterTimeout)
	defer cancel()
	res := l.m.cfg.Sender.Send(ctx, l.binding, 0)
	t := l.target()
	l.m.log.Info("unregistered", "consumer", t.Key.Consumer, "trunk", t.Key.ID,
		"status", res.Status, "error", res.Err)
}

// send sends one REGISTER. A panic in it (it parses the registrar's challenge, Expires and
// Min-Expires) is logged, counted (sip_panics_total{component="register"}) and makes the
// attempt a failure, which the loop retries with back-off (audit DOS-7, ADR 0042).
func (l *loop) send(ctx context.Context) (res Result) {
	defer func() {
		if pe := core.Contained(l.m.log, core.ComponentRegister, "panic sending a REGISTER", recover()); pe != nil {
			res = Result{Err: pe}
		}
	}()
	return l.m.cfg.Sender.Send(ctx, l.binding, l.expires)
}
