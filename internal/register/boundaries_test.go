package register

import (
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/trunks"
)

// TestRefreshDelayBoundaries pins RefreshDelay where its rules hand over: half the grant
// up to 60 s, grant − 30 s from there, and the 5 s floor.
func TestRefreshDelayBoundaries(t *testing.T) {
	for _, tc := range []struct{ granted, want time.Duration }{
		{60*time.Second - time.Millisecond, 30*time.Second - time.Millisecond},   // grant − 30 s
		{60 * time.Second, 30 * time.Second},                                     // both rules agree
		{60*time.Second + 2*time.Millisecond, 30*time.Second + time.Millisecond}, // half
		{35 * time.Second, 5 * time.Second},                                      // grant − 30 s = floor
		{35*time.Second + time.Nanosecond, 5*time.Second + time.Nanosecond},
		{10 * time.Second, 5 * time.Second}, // floor, half the grant
		{MaxExpires, MaxExpires / 2},
		{5 * time.Second, 2500 * time.Millisecond}, // short grant: refreshed before it lapses
		{3 * time.Second, 1500 * time.Millisecond},
	} {
		if got := RefreshDelay(tc.granted); got != tc.want {
			t.Errorf("RefreshDelay(%v) = %v, want %v", tc.granted, got, tc.want)
		}
		if got := RefreshDelay(tc.granted); tc.granted > 2*MinShortRefresh && got >= tc.granted {
			t.Errorf("RefreshDelay(%v) = %v: refresh at or after the expiry", tc.granted, got)
		}
	}
}

// TestRegistrarChangesExpiresOnRefresh: each refresh is scheduled from what the registrar
// granted that time (shorter, then longer), the expiry shown follows each grant, and every
// REGISTER still asks for the configured expiry.
func TestRegistrarChangesExpiresOnRefresh(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(
		Result{Status: 200, Granted: 300 * time.Second},
		Result{Status: 200, Granted: 60 * time.Second},
		Result{Status: 200, Granted: 3600 * time.Second},
	)
	r.reg.put(target(1, 3600*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.waitWaiter(t, 150*time.Second)
	r.clock.Advance(150 * time.Second)
	r.waitSends(t, 2)
	waitFor(t, "expiry of the 60 s grant", func() bool {
		return r.reg.state(mainKey).ExpiresAt.Equal(t0.Add(150*time.Second + 60*time.Second))
	})
	r.waitWaiter(t, 30*time.Second)
	r.clock.Advance(30 * time.Second)
	r.waitSends(t, 3)
	waitFor(t, "expiry of the 3600 s grant", func() bool {
		return r.reg.state(mainKey).ExpiresAt.Equal(t0.Add(180*time.Second + 3600*time.Second))
	})
	r.waitWaiter(t, 1800*time.Second)
	for i, req := range r.sender.requests() {
		if req.expires != 3600*time.Second {
			t.Errorf("REGISTER %d asked for %v", i, req.expires)
		}
	}
	if st := r.reg.state(mainKey); st.State != trunks.RegistrationRegistered || st.Failures != 0 {
		t.Errorf("state %+v", st)
	}
}

// TestRetryDueExactlyAtExpiry: after a failed refresh the retry falls due at the very
// instant the binding expires. The edge never shows an expired binding as registered, sends
// one REGISTER for that instant (not one per timer), and is registered again once it
// succeeds.
func TestRetryDueExactlyAtExpiry(t *testing.T) {
	r := newRig(t, func(c *Config) { c.BackoffBase = 150 * time.Second })
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	r.waitState(t, trunks.RegistrationRegistered)
	r.sender.push(Result{Status: 500})
	r.waitWaiter(t, 150*time.Second)
	r.clock.Advance(150 * time.Second) // refresh fails; retry at +150 s = the expiry
	r.waitSends(t, 2)
	waitFor(t, "failed refresh recorded", func() bool { return r.reg.state(mainKey).LastSIPStatus == 500 })
	r.waitWaiter(t, 150*time.Second)
	r.clock.Advance(150 * time.Second)
	r.waitSends(t, 3)
	st := r.waitState(t, trunks.RegistrationRegistered)
	if !st.ExpiresAt.After(r.clock.Now()) {
		t.Errorf("registered with an expiry in the past: %+v (now %v)", st, r.clock.Now())
	}
	time.Sleep(20 * time.Millisecond)
	if n := r.sender.count(); n != 3 {
		t.Errorf("%d REGISTERs, want 3 (one at the shared instant)", n)
	}
}

// TestShortGrantIsRefreshedBeforeExpiry: a registrar granting less than the refresh
// floor (here 6 s) still gets its refresh before the binding lapses (at the 5 s floor),
// and the binding is never reported registered past its expiry.
func TestShortGrantIsRefreshedBeforeExpiry(t *testing.T) {
	r := newRig(t, nil)
	r.sender.push(Result{Status: 200, Granted: 6 * time.Second}, Result{Status: 200, Granted: 6 * time.Second})
	r.reg.put(target(1, 300*time.Second))
	r.mgr.Kick()
	st := r.waitState(t, trunks.RegistrationRegistered)
	if !st.ExpiresAt.Equal(t0.Add(6 * time.Second)) {
		t.Fatalf("expires %v", st.ExpiresAt)
	}
	r.waitWaiter(t, MinRefresh)
	r.clock.Advance(MinRefresh)
	r.waitSends(t, 2)
	waitFor(t, "refreshed", func() bool { return r.reg.state(mainKey).ExpiresAt.Equal(t0.Add(11 * time.Second)) })
	if st := r.reg.state(mainKey); st.State != trunks.RegistrationRegistered {
		t.Errorf("state %+v", st)
	}
}
