package trunks

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	siplib "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/netguard"
	"github.com/sapieonic/gossip/internal/sip"
)

var (
	loopback = netip.MustParseAddr("127.0.0.1")
	extIP    = netip.MustParseAddr("198.51.100.7") // written into Via and Contact
)

const (
	uasRealm = "carrier.test"
	uasUser  = "acct_1"
	uasPass  = "pw-for-tests"
)

// uas is a minimal trunk: a sipgo server on 127.0.0.1 answering OPTIONS and
// REGISTER as told, with an optional digest challenge.
type uas struct {
	addr netip.AddrPort

	mu        sync.Mutex
	status    int // final status after authentication; 0: no response
	challenge int // 401 or 407 to demand digest; 0: none
	realm     string
	requests  []*siplib.Request
}

func newUAS(t *testing.T) *uas {
	t.Helper()
	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &uas{addr: conn.LocalAddr().(*net.UDPAddr).AddrPort(), status: 200, realm: uasRealm}
	srv.OnOptions(u.handle)
	srv.OnRegister(u.handle)
	go func() { _ = srv.ServeUDP(conn) }()
	t.Cleanup(func() {
		_ = ua.Close()
		_ = conn.Close()
	})
	return u
}

func (u *uas) set(status, challenge int) {
	u.mu.Lock()
	u.status, u.challenge = status, challenge
	u.mu.Unlock()
}

func (u *uas) received() []*siplib.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*siplib.Request(nil), u.requests...)
}

func (u *uas) handle(req *siplib.Request, tx siplib.ServerTransaction) {
	u.mu.Lock()
	u.requests = append(u.requests, req.Clone())
	status, challenge, realm := u.status, u.challenge, u.realm
	u.mu.Unlock()
	if status == 0 {
		return // never answer
	}
	if challenge != 0 {
		authName, chalName := "Authorization", "WWW-Authenticate"
		if challenge == 407 {
			authName, chalName = "Proxy-Authorization", "Proxy-Authenticate"
		}
		chal := &digest.Challenge{Realm: realm, Nonce: "n0nce", Algorithm: "MD5", QOP: []string{"auth"}}
		h := req.GetHeader(authName)
		if h == nil {
			res := siplib.NewResponseFromRequest(req, challenge, "Unauthorized", nil) //nolint:misspell // SIP reason phrase
			res.AppendHeader(siplib.NewHeader(chalName, chal.String()))
			_ = tx.Respond(res)
			return
		}
		if !validDigest(h.Value(), chal, req.Method.String()) {
			_ = tx.Respond(siplib.NewResponseFromRequest(req, 403, "Forbidden", nil))
			return
		}
	}
	_ = tx.Respond(siplib.NewResponseFromRequest(req, status, "Status", nil))
}

func validDigest(value string, chal *digest.Challenge, method string) bool {
	cred, err := digest.ParseCredentials(value)
	if err != nil || cred.Username != uasUser {
		return false
	}
	want, err := digest.Digest(chal, digest.Options{
		Method: method, URI: cred.URI, Username: uasUser, Password: uasPass,
		Cnonce: cred.Cnonce, Count: cred.Nc,
	})
	return err == nil && want.Response == cred.Response
}

// sipRig is our SIP stack on 127.0.0.1 whose source filter is fed by a
// registry with a loopback-allowing guard, and the real SIP prober.
type sipRig struct {
	r      *Registry
	stack  *sip.Stack
	filter *netguard.SourceFilter
	uas    *uas
}

func newSIPRig(t *testing.T, probeTimeout time.Duration) *sipRig {
	t.Helper()
	filter := netguard.NewSourceFilter(netguard.Limits{})
	stack, err := sip.New(sip.Config{BindIP: loopback, ExternalIP: extIP, Filter: filter, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := stack.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = stack.Close()
	})
	rig := &sipRig{stack: stack, filter: filter, uas: newUAS(t)}
	rig.r = New(Config{
		Guard:   PublicGuard{Resolver: newResolver("trunk.test", []netip.Addr{loopback})}.AllowLoopbackForTests(),
		Sources: filter,
		Prober:  NewSIPProber(stack, probeTimeout),
		Logger:  testLogger(),
	})
	t.Cleanup(rig.r.Close)
	return rig
}

func (rig *sipRig) put(t *testing.T, id string, mod func(*Spec)) {
	t.Helper()
	s := validSpec()
	s.Host = "trunk.test"
	s.Port = ptr(int(rig.uas.addr.Port()))
	s.Options = &OptionsSpec{Enabled: ptr(false)} // probes only through Check
	if mod != nil {
		mod(&s)
	}
	mustPut(t, rig.r, agency, id, s)
}

func TestSIPProbe(t *testing.T) {
	rig := newSIPRig(t, 300*time.Millisecond)
	ipAuth := func(s *Spec) { s.Auth = AuthSpec{Mode: AuthIP} }
	tests := []struct {
		name      string
		mod       func(*Spec)
		status    int
		challenge int
		kind      ProbeKind
		result    ProbeResult
		sip       int
	}{
		{"options 200", nil, 200, 0, KindOptions, ResultOK, 200},
		{"options 404 is alive", nil, 404, 0, KindOptions, ResultOK, 404},
		{"options 405 is alive", ipAuth, 405, 0, KindOptions, ResultOK, 405},
		{"options 503", nil, 503, 0, KindOptions, ResultRejected, 503},
		{"options 408", nil, 408, 0, KindOptions, ResultRejected, 408},
		{"options no response", nil, 0, 0, KindOptions, ResultTimeout, 0},
		{"options digest 401", nil, 200, 401, KindOptions, ResultOK, 200},
		{"options digest 407", nil, 200, 407, KindOptions, ResultOK, 200},
		{"options challenge without credentials is alive", ipAuth, 200, 401, KindOptions, ResultOK, 401},
		{"options wrong password", func(s *Spec) { s.Auth.Password = "nope" }, 200, 401, KindOptions, ResultOK, 403},
		{"options foreign realm not answered", func(s *Spec) { s.Auth.Realm = ptr("other") }, 200, 401, KindOptions, ResultOK, 401},
		{"register digest", regOn, 200, 401, KindRegister, ResultOK, 200},
		{"register wrong password", func(s *Spec) { regOn(s); s.Auth.Password = "nope" }, 200, 401, KindRegister, ResultRejected, 403},
		{"register foreign realm", func(s *Spec) { regOn(s); s.Auth.Realm = ptr("other") }, 200, 401, KindRegister, ResultRejected, 401},
		{"register 503", regOn, 503, 0, KindRegister, ResultRejected, 503},
		{"register no response", regOn, 0, 0, KindRegister, ResultTimeout, 0},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "t" + string(rune('a'+i))
			rig.put(t, id, tt.mod)
			rig.uas.set(tt.status, tt.challenge)
			before := len(rig.uas.received())
			res, err := rig.r.Check(context.Background(), agency, id)
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			if res.SIPStatus != nil {
				got = *res.SIPStatus
			}
			if res.Kind != tt.kind || res.Result != tt.result || got != tt.sip {
				t.Fatalf("Check = kind %s result %s sip %d, want %s %s %d", res.Kind, res.Result, got, tt.kind, tt.result, tt.sip)
			}
			if (res.RTTMs == nil) != (tt.sip == 0) {
				t.Fatalf("rtt_ms %v with sip %d", res.RTTMs, tt.sip)
			}
			reqs := rig.uas.received()[before:]
			if len(reqs) == 0 {
				t.Fatal("UAS received nothing")
			}
			checkRequest(t, reqs[0], tt.kind)
		})
	}
}

func regOn(s *Spec) {
	s.Register = &RegisterSpec{Enabled: true, ExpiresS: ptr(600), ContactUser: ptr("918045671234")}
}

// checkRequest asserts what a probe looks like on the wire: ExternalIP in
// Via and Contact, the trunk host in the Request-URI, From and To as
// expected for the method.
func checkRequest(t *testing.T, req *siplib.Request, kind ProbeKind) {
	t.Helper()
	wantMethod := siplib.OPTIONS
	if kind == KindRegister {
		wantMethod = siplib.REGISTER
	}
	if req.Method != wantMethod {
		t.Fatalf("method %s", req.Method)
	}
	if via := req.Via(); via == nil || via.Host != extIP.String() {
		t.Fatalf("Via %v", req.Via())
	}
	c := req.Contact()
	if c == nil || c.Address.Host != extIP.String() {
		t.Fatalf("Contact %v", c)
	}
	if req.Recipient.Host != "trunk.test" || req.Recipient.User != "" {
		t.Fatalf("Request-URI %s", req.Recipient.String())
	}
	if kind == KindRegister {
		if c.Address.User != "918045671234" || req.GetHeader("Expires").Value() != "600" {
			t.Fatalf("REGISTER Contact %s Expires %v", c.Address.String(), req.GetHeader("Expires"))
		}
		if req.To().Address.User != uasUser || req.From().Address.User != uasUser {
			t.Fatalf("REGISTER To %s From %s", req.To().Address.String(), req.From().Address.String())
		}
	}
}

// TestSourceFilterFedByRegistry: our stack drops the trunk's responses
// until the registry pushes the trunk's pinned address to the filter, and
// again after the trunk is deleted.
func TestSourceFilterFedByRegistry(t *testing.T) {
	rig := newSIPRig(t, 300*time.Millisecond)
	if rig.filter.Allowed(loopback) {
		t.Fatal("filter allows 127.0.0.1 before any trunk")
	}
	rig.put(t, "main", nil)
	if !rig.filter.Allowed(loopback) {
		t.Fatal("pinned address not pushed to the filter")
	}
	if keys := rig.r.BySource(loopback); len(keys) != 1 || keys[0] != (core.TrunkKey{Consumer: agency, ID: "main"}) {
		t.Fatalf("BySource = %v", keys)
	}
	res, err := rig.r.Check(context.Background(), agency, "main")
	if err != nil || res.Result != ResultOK {
		t.Fatalf("Check = %+v %v", res, err)
	}

	// With the trunk gone the response is dropped before parsing: timeout.
	tg, _ := rig.r.Target(core.TrunkKey{Consumer: agency, ID: "main"})
	if err := rig.r.Delete(agency, "main"); err != nil {
		t.Fatal(err)
	}
	if rig.filter.Allowed(loopback) {
		t.Fatal("deleted trunk still allowed")
	}
	out := NewSIPProber(rig.stack, 300*time.Millisecond).Probe(context.Background(), tg, KindOptions)
	if out.Result != ResultTimeout {
		t.Fatalf("probe with the source dropped = %+v", out)
	}
}

func TestSIPProbeStateThroughLoop(t *testing.T) {
	rig := newSIPRig(t, 200*time.Millisecond)
	clock := newFakeClock()
	rig.r.Close()
	rig.r = New(Config{
		Guard:   PublicGuard{Resolver: newResolver("trunk.test", []netip.Addr{loopback})}.AllowLoopbackForTests(),
		Sources: rig.filter,
		Prober:  NewSIPProber(rig.stack, 200*time.Millisecond),
		Clock:   clock,
		Jitter:  func(time.Duration, bool) time.Duration { return time.Second },
		Logger:  testLogger(),
	})
	t.Cleanup(rig.r.Close)
	rig.uas.set(503, 0)
	rig.put(t, "main", func(s *Spec) { s.Options = &OptionsSpec{IntervalS: ptr(10)} })
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	for i := 1; i <= FailuresToDown; i++ {
		waitFor(t, "loop asleep", func() bool { return clock.pending() == 1 })
		clock.Advance(time.Second)
		waitFor(t, "probe answered", func() bool {
			v, _ := rig.r.Get(agency, "main")
			return v.OptionsStatus.ConsecutiveFailures == i
		})
	}
	if err := rig.r.Dialable(key); !errors.Is(err, ErrTrunkDown) {
		t.Fatalf("Dialable = %v", err)
	}
	rig.uas.set(200, 0)
	waitFor(t, "loop asleep", func() bool { return clock.pending() == 1 })
	clock.Advance(time.Second)
	waitFor(t, "trunk up", func() bool { return rig.r.Dialable(key) == nil })
}

func TestSIPProbeWithoutAddresses(t *testing.T) {
	p := NewSIPProber(nil, 0)
	if p.timeout != DefaultProbeTimeout {
		t.Fatalf("timeout %v", p.timeout)
	}
	if out := p.Probe(context.Background(), Target{}, KindOptions); out.Result != ResultError {
		t.Fatalf("probe without addresses = %+v", out)
	}
}

func TestClassify(t *testing.T) {
	for _, tt := range []struct {
		kind   ProbeKind
		status int
		want   ProbeResult
	}{
		{KindOptions, 200, ResultOK}, {KindOptions, 302, ResultOK}, {KindOptions, 481, ResultOK},
		{KindOptions, 500, ResultOK}, {KindOptions, 603, ResultOK},
		{KindOptions, 408, ResultRejected}, {KindOptions, 503, ResultRejected},
		{KindRegister, 200, ResultOK}, {KindRegister, 202, ResultOK},
		{KindRegister, 401, ResultRejected}, {KindRegister, 423, ResultRejected}, {KindRegister, 302, ResultRejected},
	} {
		if got := classify(tt.kind, tt.status); got != tt.want {
			t.Errorf("classify(%s, %d) = %s, want %s", tt.kind, tt.status, got, tt.want)
		}
	}
}

func TestNewRegisterRequest(t *testing.T) {
	tg := Target{
		Host: "sip.carrier.test", Port: 5080, Transport: sip.UDP,
		Addresses: []netip.Addr{netip.MustParseAddr("45.10.20.30")},
		Auth:      Auth{Mode: AuthDigest, Username: "acct_1"},
		Register:  Register{Enabled: true, Expires: time.Hour, ContactUser: "918047112233"},
	}
	contact := &siplib.ContactHeader{Address: siplib.Uri{Scheme: "sip", User: tg.RegisterContactUser(), Host: "198.51.100.7", Port: 5060}}
	req, err := NewRegisterRequest(tg, contact, 120*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]string{
		"method":      req.Method.String(),
		"ruri":        req.Recipient.String(),
		"destination": req.Destination(),
		"from":        req.From().Address.String(),
		"to":          req.To().Address.String(),
		"contact":     req.Contact().Address.String(),
		"expires":     req.GetHeader("Expires").Value(),
	}
	want := map[string]string{
		"method":      "REGISTER",
		"ruri":        "sip:sip.carrier.test:5080",
		"destination": "45.10.20.30:5080",
		"from":        "sip:acct_1@sip.carrier.test",
		"to":          "sip:acct_1@sip.carrier.test",
		"contact":     "sip:918047112233@198.51.100.7:5060",
		"expires":     "120",
	}
	for k, v := range want {
		if checks[k] != v {
			t.Errorf("%s = %q, want %q", k, checks[k], v)
		}
	}
	if tag, ok := req.From().Params.Get("tag"); !ok || tag == "" {
		t.Error("From has no tag")
	}
	if _, err := NewRegisterRequest(Target{Host: "x"}, contact, time.Minute); err == nil {
		t.Error("target without addresses accepted")
	}
	tg.Register.ContactUser = ""
	if u := tg.RegisterContactUser(); u != "acct_1" {
		t.Errorf("contact user default %q", u)
	}
	tg.Auth.Username = ""
	if u := tg.RegisterContactUser(); u != probeUser {
		t.Errorf("contact user without account %q", u)
	}
}
