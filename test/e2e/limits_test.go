package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
)

// noInvite fails if the trunk ever saw a call to number.
func noInvite(t testing.TB, tr *simtrunk.Trunk, number string) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	for _, c := range tr.Calls() {
		if c.State().To == number {
			t.Errorf("INVITE sent to %s although the dial was refused", number)
		}
	}
}

// endAll hangs up calls of the agency and waits for their hangup callbacks.
func (e *edge) endAll(t testing.TB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		_, _ = e.agencyCtl.Hangup(context.Background(), id)
		hangup(t, e.agency, id, "canceled", "", "local")
	}
}

// TestChannelCeilings: the trunk ceiling and the shared global pool refuse dials unsent
// (capacity_exceeded with the limit named), while a consumer's reserved channel stays
// usable by that consumer even when the shared pool is full.
func TestChannelCeilings(t *testing.T) {
	t.Parallel()
	// Global 3, each consumer reserves 1: one shared channel.
	e := newEdge(t, edgeConfig{globalChannels: 3, agencyMax: 3, voiceMax: 3})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	tr.SetDefaultScript(simtrunk.RingForever())
	one := trunkSpec(tr, "udp")
	one.MaxChannels = 1
	e.putTrunk(e.agencyCtl, "one", one)
	e.putTrunk(e.agencyCtl, "sim", trunkSpec(tr, "udp"))
	e.putTrunk(e.voiceCtl, "sim", trunkSpec(tr, "udp"))

	// Trunk ceiling.
	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "one", "+919835000001", "c1"))
	r := dial(t, e.agencyCtl, dialReq(e.agency, "one", "+919835000002", "c2"), "")
	if er := expectError(t, r, http.StatusServiceUnavailable, "capacity_exceeded"); er.Details["limit"] != "trunk_channels" {
		t.Errorf("details %v", er.Details)
	}
	noInvite(t, tr, "+919835000002")
	if res, err := e.agencyCtl.Health(context.Background()); err == nil && res.JSON200 != nil && res.JSON200.Trunks != nil {
		for _, th := range *res.JSON200.Trunks {
			if th.Id == "one" && th.ActiveChannels != 1 {
				t.Errorf("health active_channels %d", th.ActiveChannels)
			}
		}
	}

	// a holds agency's reserved channel; b takes the one shared channel.
	b := mustDial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919835000003", "c3"))
	r = dial(t, e.agencyCtl, dialReq(e.agency, "sim", "+919835000004", "c4"), "")
	if er := expectError(t, r, http.StatusServiceUnavailable, "capacity_exceeded"); er.Details["limit"] != "global_channels" {
		t.Errorf("details %v", er.Details)
	}
	noInvite(t, tr, "+919835000004")
	// voice-core's reservation is untouched by agency.
	v := mustDial(t, e.voiceCtl, dialReq(e.voice, "sim", "+919835000005", "c5"))
	r = dial(t, e.voiceCtl, dialReq(e.voice, "sim", "+919835000006", "c6"), "")
	expectError(t, r, http.StatusServiceUnavailable, "capacity_exceeded")

	// Freed channels are usable again.
	e.endAll(t, a.Id, b.Id)
	_, _ = e.voiceCtl.Hangup(context.Background(), v.Id)
	hangup(t, e.voice, v.Id, "canceled", "", "local")
	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "one", "+919835000007", "c7"))
	e.endAll(t, c.Id)
}

// TestTrunkCPS: the per-trunk token bucket spaces INVITEs (a second dial at cps 1 waits
// about a second) and refuses unsent when the wait would be too long (capacity_exceeded,
// trunk_cps).
func TestTrunkCPS(t *testing.T) {
	t.Parallel()
	e := newEdge(t, edgeConfig{})
	tr := newTrunk(t, simtrunk.Options{IP: "127.0.0.1", DisableTCP: true})
	tr.SetDefaultScript(simtrunk.RingForever())
	paced := trunkSpec(tr, "udp")
	paced.Cps = 1
	e.putTrunk(e.agencyCtl, "paced", paced)
	slow := trunkSpec(tr, "udp")
	slow.Cps = 0.2
	e.putTrunk(e.agencyCtl, "slow", slow)

	a := mustDial(t, e.agencyCtl, dialReq(e.agency, "paced", "+919836000001", "p1"))
	b := mustDial(t, e.agencyCtl, dialReq(e.agency, "paced", "+919836000002", "p2"))
	inviteAt := func(n string) time.Time {
		m, err := waitCall(t, tr, n).WaitMessage(ctxT(t, 5*time.Second), simtrunk.Received("INVITE"))
		if err != nil {
			t.Fatal(err)
		}
		return m.Time
	}
	if gap := inviteAt("+919836000002").Sub(inviteAt("+919836000001")); gap < 800*time.Millisecond {
		t.Errorf("INVITEs %s apart at cps 1", gap)
	}

	c := mustDial(t, e.agencyCtl, dialReq(e.agency, "slow", "+919836000003", "p3"))
	r := dial(t, e.agencyCtl, dialReq(e.agency, "slow", "+919836000004", "p4"), "")
	if er := expectError(t, r, http.StatusServiceUnavailable, "capacity_exceeded"); er.Details["limit"] != "trunk_cps" ||
		er.RetryAfterS == nil {
		t.Errorf("error %+v", er)
	}
	noInvite(t, tr, "+919836000004")
	e.endAll(t, a.Id, b.Id, c.Id)
}
