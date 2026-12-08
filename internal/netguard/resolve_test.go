package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
)

type fakeResolver struct {
	m     map[string][]string
	err   error
	calls int
}

func (r *fakeResolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	r.calls++
	if network != "ip" {
		return nil, errors.New("unexpected network " + network)
	}
	if r.err != nil {
		return nil, r.err
	}
	ss, ok := r.m[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestResolvePublic(t *testing.T) {
	r := &fakeResolver{m: map[string][]string{
		"sip.carrier.example":   {"52.66.1.20", "52.66.1.21"},
		"dup.carrier.example":   {"52.66.1.20", "::ffff:52.66.1.20", "2600:1f18::5"},
		"mixed.carrier.example": {"52.66.1.20", "10.20.30.40"},
		"v6ll.carrier.example":  {"2600:1f18::5", "fe80::1"},
		"pbx.corp.example":      {"10.20.30.40"},
		"localhost":             {"127.0.0.1", "::1"},
		"meta.example":          {"169.254.169.254"},
		"cgnat.example":         {"100.64.1.1"},
		"self.example":          {"52.66.1.10"},
		"empty.example":         {},
		"mcast.example":         {"239.1.1.1"},
		"doc.example":           {"192.0.2.10"},
	}}
	own := addrs("52.66.1.10", "10.0.1.5")
	tests := []struct {
		host        string
		want        []netip.Addr
		problem     string
		wantAddrs   []netip.Addr
		resolverHit bool
	}{
		{host: "sip.carrier.example", want: addrs("52.66.1.20", "52.66.1.21"), resolverHit: true},
		{host: "sip.carrier.example.", want: addrs("52.66.1.20", "52.66.1.21"), resolverHit: true},
		{host: "dup.carrier.example", want: addrs("52.66.1.20", "2600:1f18::5"), resolverHit: true},
		{host: "52.66.1.30", want: addrs("52.66.1.30")},
		{host: "[2600:1f18::9]", want: addrs("2600:1f18::9")},
		{host: "mixed.carrier.example", problem: ProblemPrivate, wantAddrs: addrs("52.66.1.20", "10.20.30.40"), resolverHit: true},
		{host: "v6ll.carrier.example", problem: ProblemLinkLocal, wantAddrs: addrs("2600:1f18::5", "fe80::1"), resolverHit: true},
		{host: "pbx.corp.example", problem: ProblemPrivate, wantAddrs: addrs("10.20.30.40"), resolverHit: true},
		{host: "localhost", problem: ProblemLoopback, wantAddrs: addrs("127.0.0.1", "::1"), resolverHit: true},
		{host: "meta.example", problem: ProblemLinkLocal, wantAddrs: addrs("169.254.169.254"), resolverHit: true},
		{host: "cgnat.example", problem: ProblemPrivate, wantAddrs: addrs("100.64.1.1"), resolverHit: true},
		{host: "self.example", problem: ProblemOwn, wantAddrs: addrs("52.66.1.10"), resolverHit: true},
		{host: "mcast.example", problem: ProblemReserved, wantAddrs: addrs("239.1.1.1"), resolverHit: true},
		{host: "doc.example", problem: ProblemReserved, wantAddrs: addrs("192.0.2.10"), resolverHit: true},
		{host: "empty.example", problem: ProblemNoAddresses, resolverHit: true},
		{host: "missing.example", problem: ProblemNoAddresses, resolverHit: true},
		{host: "10.0.1.5", problem: ProblemOwn, wantAddrs: addrs("10.0.1.5")},
		{host: "127.0.0.1", problem: ProblemLoopback, wantAddrs: addrs("127.0.0.1")},
		{host: "::ffff:127.0.0.1", problem: ProblemLoopback, wantAddrs: addrs("127.0.0.1")},
		{host: "0.0.0.0", problem: ProblemReserved, wantAddrs: addrs("0.0.0.0")},
		{host: "", problem: ProblemInvalidHost},
		{host: "bad_name.example", problem: ProblemInvalidHost},
		{host: "-x.example", problem: ProblemInvalidHost},
		{host: "a..example", problem: ProblemInvalidHost},
		{host: "2130706433", problem: ProblemInvalidHost},
		{host: "127.1", problem: ProblemInvalidHost},
		{host: "0x7f.0.0.1", problem: ProblemInvalidHost},
		{host: "sip.carrier.example:5060", problem: ProblemInvalidHost},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			before := r.calls
			got, err := ResolvePublic(context.Background(), r, tt.host, own)
			if hit := r.calls > before; hit != tt.resolverHit {
				t.Errorf("resolver called = %v, want %v", hit, tt.resolverHit)
			}
			if tt.problem == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !slices.Equal(got, tt.want) {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
				return
			}
			var he *HostError
			if !errors.As(err, &he) {
				t.Fatalf("err = %v, want *HostError", err)
			}
			if got != nil {
				t.Errorf("addresses returned with an error: %v", got)
			}
			if he.Problem != tt.problem {
				t.Errorf("problem = %q, want %q", he.Problem, tt.problem)
			}
			if !slices.Equal(he.Addresses, tt.wantAddrs) {
				t.Errorf("addresses = %v, want %v", he.Addresses, tt.wantAddrs)
			}
			if he.Error() == "" {
				t.Error("empty error text")
			}
		})
	}
}

func TestResolvePublicResolverError(t *testing.T) {
	boom := errors.New("server misbehaving")
	r := &fakeResolver{err: boom}
	_, err := ResolvePublic(context.Background(), r, "sip.carrier.example", nil)
	var he *HostError
	if !errors.As(err, &he) || he.Problem != ProblemUnresolvable {
		t.Fatalf("err = %v", err)
	}
	if !errors.Is(err, boom) {
		t.Fatal("underlying error not wrapped")
	}
}
