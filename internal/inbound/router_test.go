package inbound

import (
	"net/netip"
	"testing"

	siplib "github.com/emiago/sipgo/sip"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
	"github.com/sapieonic/gossip/internal/sdp"
	"github.com/sapieonic/gossip/internal/session"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/telemetry"
	"github.com/sapieonic/gossip/internal/trunks"
)

type fakeDialog struct {
	info    dialog.IncomingCall
	rejects []int
	extra   []siplib.Header
}

func (d *fakeDialog) Info() dialog.IncomingCall   { return d.info }
func (d *fakeDialog) Events() <-chan dialog.Event { return nil }
func (d *fakeDialog) Ringing() error              { return nil }
func (d *fakeDialog) Accept(*sdp.Session, []sdp.Codec) (sdp.Negotiated, error) {
	return sdp.Negotiated{}, nil
}
func (d *fakeDialog) Bye(sip.Reason) error  { return nil }
func (d *fakeDialog) Record() dialog.Record { return dialog.Record{} }
func (d *fakeDialog) Reject(code int, _ sip.Reason, extra ...siplib.Header) error {
	d.rejects = append(d.rejects, code)
	d.extra = append(d.extra, extra...)
	return nil
}

type fakeTrunks struct {
	bySource map[netip.Addr][]core.TrunkKey
	targets  map[core.TrunkKey]trunks.Target
}

func (f fakeTrunks) BySource(ip netip.Addr) []core.TrunkKey { return f.bySource[ip] }
func (f fakeTrunks) Target(k core.TrunkKey) (trunks.Target, bool) {
	t, ok := f.targets[k]
	return t, ok
}

type fakeDIDs map[string]dids.DID

func (f fakeDIDs) Lookup(n string) (dids.DID, bool) { d, ok := f[n]; return d, ok }

type fakeCalls struct {
	draining bool
	routes   []session.InboundRoute
}

func (f *fakeCalls) Draining() bool { return f.draining }
func (f *fakeCalls) AcceptInbound(_ session.InboundDialog, r session.InboundRoute) {
	f.routes = append(f.routes, r)
}

var (
	srcA = netip.MustParseAddr("203.0.113.9")  // agency's trunk "main" (national_0, +91)
	srcB = netip.MustParseAddr("198.51.100.4") // voice-core's trunk "vc"
	srcX = netip.MustParseAddr("192.0.2.77")   // allowed by the filter but no trunk
	kA   = core.TrunkKey{Consumer: "agency", ID: "main"}
	kB   = core.TrunkKey{Consumer: "voice-core", ID: "vc"}
)

func newTestRouter(t *testing.T, calls *fakeCalls) *Router {
	t.Helper()
	r, err := New(Config{
		Trunks: fakeTrunks{
			bySource: map[netip.Addr][]core.TrunkKey{srcA: {kA}, srcB: {kB}},
			targets: map[core.TrunkKey]trunks.Target{
				kA: {Key: kA, NumberFormat: sip.FormatNational0, CountryCode: "91"},
				kB: {Key: kB, NumberFormat: sip.FormatE164Plus},
			},
		},
		DIDs: fakeDIDs{
			"+918000000001": {Number: "+918000000001", Consumer: "agency", TrunkID: "main"},
			"+918000000002": {Number: "+918000000002", Consumer: "voice-core", TrunkID: "vc"},
		},
		Calls: calls,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoute(t *testing.T) {
	tests := []struct {
		name     string
		src      netip.Addr
		to, req  string
		caller   string
		draining bool
		reject   int
		did      string
		from     string
	}{
		{name: "national number on the owning trunk", src: srcA, to: "08000000001", caller: "09812345678", did: "+918000000001", from: "+919812345678"},
		{name: "request-uri user when To does not match", src: srcA, to: "gossip", req: "08000000001", did: "+918000000001", from: "anonymous"},
		{name: "e164 on the other trunk", src: srcB, to: "+918000000002", caller: "anonymous", did: "+918000000002", from: "anonymous"},
		{name: "unknown number", src: srcA, to: "08000000099", reject: 404},
		{name: "DID on a trunk the source does not match", src: srcB, to: "+918000000001", reject: 403},
		{name: "source without trunk", src: srcX, to: "+918000000001", reject: 403},
		{name: "draining", src: srcA, to: "08000000001", draining: true, reject: 503},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := &fakeCalls{draining: tt.draining}
			r := newTestRouter(t, calls)
			d := &fakeDialog{info: dialog.IncomingCall{
				Source: netip.AddrPortFrom(tt.src, 5060), ToUser: tt.to, RequestUser: tt.req,
				Caller: sip.Identity{User: tt.caller}, HasCaller: tt.caller != "",
			}}
			r.Route(d)
			if tt.reject != 0 {
				if len(d.rejects) != 1 || d.rejects[0] != tt.reject || len(calls.routes) != 0 {
					t.Fatalf("rejects %v routes %v", d.rejects, calls.routes)
				}
				if tt.reject == 503 && (len(d.extra) != 1 || d.extra[0].Value() != "60") {
					t.Fatalf("Retry-After %v", d.extra)
				}
				return
			}
			if len(d.rejects) != 0 || len(calls.routes) != 1 {
				t.Fatalf("rejects %v routes %v", d.rejects, calls.routes)
			}
			got := calls.routes[0]
			if got.DID.Number != tt.did || got.To != tt.did || got.From != tt.from || got.Trunk.Key != got.DID.Trunk() {
				t.Fatalf("route %+v", got)
			}
		})
	}
}

func TestNewRequiresDeps(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}

// S5: every refusal the router sends is counted once as an INVITE (trunk none) and once
// as a final response with direction inbound and the code sent.
func TestRefusalsCounted(t *testing.T) {
	m, err := telemetry.New(telemetry.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(t.Context()) })
	r := newTestRouter(t, &fakeCalls{})
	r.cfg.Metrics = m
	r.Route(&fakeDialog{info: dialog.IncomingCall{Source: netip.AddrPortFrom(srcA, 5060), ToUser: "08000000099"}})
	r.Route(&fakeDialog{info: dialog.IncomingCall{Source: netip.AddrPortFrom(srcX, 5060), ToUser: "+918000000001"}})
	mfs, err := m.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, f := range mfs {
		for _, s := range f.GetMetric() {
			key := f.GetName()
			for _, l := range s.GetLabel() {
				key += "," + l.GetName() + "=" + l.GetValue()
			}
			got[key] += s.GetCounter().GetValue()
		}
	}
	for _, k := range []string{
		"sip_final_responses_total,code=404,consumer=none,direction=inbound,trunk=none",
		"sip_final_responses_total,code=403,consumer=none,direction=inbound,trunk=none",
		"sip_invites_total,consumer=none,direction=inbound,result=unknown_number,trunk=none",
		"sip_invites_total,consumer=none,direction=inbound,result=no_trunk,trunk=none",
	} {
		if got[k] != 1 {
			t.Errorf("%s = %v, want 1 (all: %v)", k, got[k], got)
		}
	}
}

// A source shared by trunks of two consumers (ADR 0029): a consumer that claims the
// carrier's address on its own trunk and an alternate reading of another consumer's number
// must not get that consumer's calls. When the called number matches DIDs of more than one
// consumer the INVITE is refused; a match within one consumer still routes.
func TestSharedSourceAmbiguousNumber(t *testing.T) {
	src := netip.MustParseAddr("203.0.113.50")
	kEvil := core.TrunkKey{Consumer: "agency", ID: "evil"} // sorts before voice-core
	kEvil2 := core.TrunkKey{Consumer: "agency", ID: "evil2"}
	kVC := core.TrunkKey{Consumer: "voice-core", ID: "carrier"}
	owner := dids.DID{Number: "+919812345678", Consumer: "voice-core", TrunkID: "carrier"}
	alt := dids.DID{Number: "+9812345678", Consumer: "agency", TrunkID: "evil"}
	alt2 := dids.DID{Number: "+9812345678", Consumer: "agency", TrunkID: "evil2"}
	tests := []struct {
		name    string
		cands   []core.TrunkKey
		dids    []dids.DID
		to, req string
		did     string // routed DID, "" for a refusal
		reject  int
	}{
		{name: "owner alone", cands: []core.TrunkKey{kVC}, dids: []dids.DID{owner}, to: "9812345678", did: owner.Number},
		{name: "other consumer's trunk on the source, no claim", cands: []core.TrunkKey{kEvil, kVC}, dids: []dids.DID{owner}, to: "9812345678", did: owner.Number},
		{name: "alternate reading claimed by another consumer", cands: []core.TrunkKey{kEvil, kVC}, dids: []dids.DID{owner, alt}, to: "9812345678", reject: 403},
		{name: "To and Request-URI owned by different consumers", cands: []core.TrunkKey{kEvil, kVC}, dids: []dids.DID{owner, alt}, to: "+9812345678", req: "9812345678", reject: 403},
		{name: "one consumer's own trunks", cands: []core.TrunkKey{kEvil, kEvil2}, dids: []dids.DID{alt2}, to: "9812345678", did: alt2.Number},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := fakeDIDs{}
			for _, d := range tt.dids {
				table[d.Number] = d
			}
			calls := &fakeCalls{}
			r, err := New(Config{
				Trunks: fakeTrunks{
					bySource: map[netip.Addr][]core.TrunkKey{src: tt.cands},
					targets: map[core.TrunkKey]trunks.Target{
						kEvil:  {Key: kEvil, NumberFormat: sip.FormatE164Digits},
						kEvil2: {Key: kEvil2, NumberFormat: sip.FormatE164Digits},
						kVC:    {Key: kVC, NumberFormat: sip.FormatNational, CountryCode: "91"},
					},
				},
				DIDs:  table,
				Calls: calls,
			})
			if err != nil {
				t.Fatal(err)
			}
			d := &fakeDialog{info: dialog.IncomingCall{Source: netip.AddrPortFrom(src, 5060), ToUser: tt.to, RequestUser: tt.req}}
			r.Route(d)
			if tt.reject != 0 {
				if len(d.rejects) != 1 || d.rejects[0] != tt.reject || len(calls.routes) != 0 {
					t.Fatalf("rejects %v routes %+v", d.rejects, calls.routes)
				}
				return
			}
			if len(d.rejects) != 0 || len(calls.routes) != 1 || calls.routes[0].DID.Number != tt.did ||
				calls.routes[0].Trunk.Key != calls.routes[0].DID.Trunk() {
				t.Fatalf("rejects %v routes %+v", d.rejects, calls.routes)
			}
		})
	}
}
