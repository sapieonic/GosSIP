package register

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/trunks"
	"github.com/sapieonic/gossip/test/simtrunk"
)

var (
	loopback = netip.MustParseAddr("127.0.0.1")
	extIP    = netip.MustParseAddr("198.51.100.7") // written into Via and Contact
)

const (
	realm       = "carrier.test"
	user        = "acct_1"
	pass        = "pw-for-tests"
	contactUser = "918047112233"
)

// sipRig is the real thing on 127.0.0.1: our SIP stack, the trunk registry
// with a loopback-allowing guard, the manager with SIPSender and a fake
// clock, and a simulated trunk acting as registrar.
type sipRig struct {
	clock *fakeClock
	reg   *trunks.Registry
	mgr   *Manager
	tr    *simtrunk.Trunk
	fails *failures
}

func newSIPRig(t *testing.T, registrar simtrunk.Registrar) *sipRig {
	t.Helper()
	rig := &sipRig{clock: newFakeClock(), fails: &failures{}}
	filter := netguard.NewSourceFilter(netguard.Limits{})
	stack, err := sip.New(sip.Config{BindIP: loopback, ExternalIP: extIP, Filter: filter, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := stack.Start(ctx); err != nil {
		t.Fatal(err)
	}
	tr, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1", DisableTCP: true, Registrar: &registrar, Now: rig.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	rig.tr = tr
	var mgr *Manager
	rig.reg = trunks.New(trunks.Config{
		Guard:    trunks.PublicGuard{}.AllowLoopbackForTests(),
		Sources:  filter,
		OnPut:    func(core.TrunkKey, bool) { mgr.Kick() },
		OnDelete: func(core.TrunkKey) { mgr.Kick() },
		Logger:   testLogger(),
	})
	mgr, err = New(Config{
		Registry:          rig.reg,
		Sender:            NewSIPSender(stack, 500*time.Millisecond),
		Clock:             rig.clock,
		Rand:              func() float64 { return 0 },
		ResyncInterval:    time.Hour,
		UnregisterTimeout: time.Second,
		OnFailure:         rig.fails.record,
		Logger:            testLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.mgr = mgr
	runCtx, stopRun := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(runCtx)
	}()
	t.Cleanup(func() {
		stopRun()
		<-done // unregisters before the stack goes
		rig.reg.Close()
		cancel()
		_ = stack.Close()
		_ = tr.Close()
	})
	return rig
}

func (rig *sipRig) put(t *testing.T, mod func(*trunks.Spec)) {
	t.Helper()
	s := trunks.Spec{
		Host:      "127.0.0.1",
		Port:      new(int(rig.tr.UDPAddr().Port())),
		Transport: "udp",
		Auth: trunks.AuthSpec{
			Mode: trunks.AuthDigest, Username: new(user), Password: core.Secret(pass), Realm: new(realm),
		},
		Register:       &trunks.RegisterSpec{Enabled: true, ExpiresS: new(300), ContactUser: new(contactUser)},
		Options:        &trunks.OptionsSpec{Enabled: new(false)},
		NumberFormat:   "e164_plus",
		CallerIDHeader: "from",
		MaxChannels:    10,
		CPS:            2,
	}
	if mod != nil {
		mod(&s)
	}
	if _, _, err := rig.reg.Put(context.Background(), agency, "main", s); err != nil {
		t.Fatal(err)
	}
}

func (rig *sipRig) view(t *testing.T) trunks.Trunk {
	t.Helper()
	v, ok := rig.reg.Get(agency, "main")
	if !ok {
		t.Fatal("trunk gone")
	}
	return v
}

func (rig *sipRig) waitState(t *testing.T, want trunks.RegistrationState) trunks.Trunk {
	t.Helper()
	var v trunks.Trunk
	waitFor(t, "registration "+string(want), func() bool {
		v = rig.view(t)
		return v.Registration.State == want
	})
	return v
}

// waitStatus waits for the n-th REGISTER outcome (1-based) at the trunk.
func (rig *sipRig) waitStatus(t *testing.T, n int) simtrunk.Registration {
	t.Helper()
	var regs []simtrunk.Registration
	waitFor(t, "REGISTER outcomes", func() bool {
		regs = rig.tr.Registrations()
		return len(regs) >= n
	})
	return regs[n-1]
}

func TestSIPRegisterAndRefresh(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}, MaxExpires: 120})
	rig.put(t, nil)
	v := rig.waitState(t, trunks.RegistrationRegistered)
	if v.Registration.ExpiresAt.String() != trunks.Timestamp(t0.Add(120*time.Second)).String() {
		t.Fatalf("expires_at %v", v.Registration.ExpiresAt)
	}
	if *v.Registration.LastSIPStatus != 200 {
		t.Fatalf("last status %d", *v.Registration.LastSIPStatus)
	}
	regs := rig.tr.Registrations()
	if len(regs) != 2 || regs[0].Status != 401 || regs[1].Status != 200 || regs[1].AuthUser != user {
		t.Fatalf("registrations %+v", regs)
	}
	first := regs[1]
	if first.AOR != user || first.Requested != 300 || first.Granted != 120 || first.Transport != "UDP" {
		t.Fatalf("REGISTER %+v", first)
	}
	if len(first.Contacts) != 1 || !strings.HasPrefix(first.Contacts[0], "sip:"+contactUser+"@198.51.100.7:") {
		t.Fatalf("contact %v", first.Contacts)
	}
	b := rig.tr.Bindings()
	if len(b) != 1 || b[0].AOR != user {
		t.Fatalf("bindings %+v", b)
	}

	// Refresh at granted/2 = 60 s, same Call-ID, higher CSeq.
	waitFor(t, "refresh timer", func() bool { return rig.clock.hasWaiterAt(60 * time.Second) })
	rig.clock.Advance(60 * time.Second)
	refresh := rig.waitStatus(t, 4)
	if refresh.Status != 200 || refresh.CallID != first.CallID || refresh.CSeq <= first.CSeq {
		t.Fatalf("refresh %+v after %+v", refresh, first)
	}
	waitFor(t, "refreshed expiry", func() bool {
		return rig.view(t).Registration.ExpiresAt.String() == trunks.Timestamp(t0.Add(180*time.Second)).String()
	})
}

func TestSIPIntervalTooBrief(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}, MinExpires: 600})
	rig.put(t, nil)
	rig.waitState(t, trunks.RegistrationRegistered)
	var statuses []int
	var asked []int
	for _, r := range rig.tr.Registrations() {
		statuses = append(statuses, r.Status)
		asked = append(asked, r.Requested)
	}
	// 401, 423 (asked 300), 401, 200 (asked 600)
	last := rig.tr.Registrations()[len(statuses)-1]
	if last.Status != 200 || last.Requested != 600 || last.Granted != 600 {
		t.Fatalf("statuses %v asked %v", statuses, asked)
	}
	if !containsInt(statuses, 423) {
		t.Fatalf("no 423 in %v", statuses)
	}
	if rig.fails.get(FailureRejected) != 0 {
		t.Fatal("423 counted as a failure")
	}
}

func containsInt(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestSIPAuthFailureBacksOffSlowly(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}})
	rig.put(t, func(s *trunks.Spec) { s.Auth.Password = "wrong" })
	v := rig.waitState(t, trunks.RegistrationFailed)
	if *v.Registration.LastSIPStatus != 403 || v.Registration.LastError == nil {
		t.Fatalf("registration %+v", v.Registration)
	}
	if rig.fails.get(FailureAuth) != 1 {
		t.Fatalf("auth failures %d", rig.fails.get(FailureAuth))
	}
	n := len(rig.tr.Registrations())
	waitFor(t, "auth retry timer", func() bool { return rig.clock.hasWaiterAt(DefaultAuthRetry) })
	rig.clock.Advance(DefaultAuthRetry)
	rig.waitStatus(t, n+2)
	waitFor(t, "second auth failure", func() bool { return rig.fails.get(FailureAuth) == 2 })
}

func TestSIPForeignRealmNotAnswered(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: "elsewhere", Users: map[string]string{user: pass}})
	rig.put(t, nil)
	v := rig.waitState(t, trunks.RegistrationFailed)
	if *v.Registration.LastSIPStatus != 401 || !strings.Contains(*v.Registration.LastError, "realm") {
		t.Fatalf("registration %+v", v.Registration)
	}
	for _, r := range rig.tr.Registrations() {
		if r.AuthUser != "" {
			t.Fatal("credentials sent to a foreign realm")
		}
	}
	if len(rig.tr.Registrations()) != 1 {
		t.Fatalf("%d REGISTERs, want 1", len(rig.tr.Registrations()))
	}
}

func TestSIPServiceUnavailableRetryAfter(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}, RejectCode: 503, RetryAfter: 42})
	rig.put(t, nil)
	v := rig.waitState(t, trunks.RegistrationFailed)
	if *v.Registration.LastSIPStatus != 503 || rig.fails.get(FailureRejected) != 1 {
		t.Fatalf("registration %+v", v.Registration)
	}
	waitFor(t, "Retry-After timer", func() bool { return rig.clock.hasWaiterAt(42 * time.Second) })
	rig.tr.SetRegistrar(simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}})
	rig.clock.Advance(42 * time.Second)
	rig.waitState(t, trunks.RegistrationRegistered)
}

func TestSIPDeleteUnregisters(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}})
	rig.put(t, nil)
	rig.waitState(t, trunks.RegistrationRegistered)
	if len(rig.tr.Bindings()) != 1 {
		t.Fatal("no binding")
	}
	if err := rig.reg.Delete(agency, "main"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "binding removed", func() bool { return len(rig.tr.Bindings()) == 0 })
	regs := rig.tr.Registrations()
	if last := regs[len(regs)-1]; last.Requested != 0 || last.Status != 200 {
		t.Fatalf("unregister %+v", last)
	}
}

func TestSIPReplaceKeepsNewBinding(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}})
	rig.put(t, nil)
	rig.waitState(t, trunks.RegistrationRegistered)
	rig.put(t, func(s *trunks.Spec) { s.Register.ExpiresS = new(900) })
	waitFor(t, "new binding", func() bool {
		b := rig.tr.Bindings()
		return len(b) == 1 && b[0].Expires == 900
	})
	rig.waitState(t, trunks.RegistrationRegistered)
}

// TestRegisteredTrunkMatchesInbound documents that inbound INVITEs from the
// registrar match the registered trunk with no extra state: its pinned
// address is one of the trunk's inbound sources.
func TestRegisteredTrunkMatchesInbound(t *testing.T) {
	rig := newSIPRig(t, simtrunk.Registrar{Realm: realm, Users: map[string]string{user: pass}})
	rig.put(t, func(s *trunks.Spec) { s.InboundSourceCIDRs = []string{"45.10.20.0/24"} })
	rig.waitState(t, trunks.RegistrationRegistered)
	keys := rig.reg.BySource(rig.tr.UDPAddr().Addr())
	if len(keys) != 1 || keys[0] != (core.TrunkKey{Consumer: agency, ID: "main"}) {
		t.Fatalf("BySource(registrar) = %v", keys)
	}
}
