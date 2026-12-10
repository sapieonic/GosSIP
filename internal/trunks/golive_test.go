package trunks

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/core"
)

// The edge-wide destination allowlist (GOSSIP_ALLOWED_DESTINATION_PREFIXES) narrows every
// trunk's allowed_prefixes: a number must match both, and the target reports the
// effective list.
func TestEdgeDestinationAllowlist(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, func(c *Config) { c.AllowedDestinationPrefixes = []string{"+91", "+1800"} })
	for _, tc := range []struct {
		name      string
		trunk     []string
		effective []string
		allowed   []string
		refused   []string
	}{
		{"trunk allows any", nil, []string{"+91", "+1800"},
			[]string{"+919876543210", "+18005550100"}, []string{"+447700900123", "+12025550100", "+9"}},
		{"trunk narrower", []string{"+9180", "+9122"}, []string{"+9180", "+9122"},
			[]string{"+918012345678", "+912212345678"}, []string{"+919876543210", "+18005550100"}},
		{"trunk wider", []string{"+9", "+1"}, []string{"+91", "+1800"},
			[]string{"+919876543210", "+18005550100"}, []string{"+971500000000", "+12025550100"}},
		{"disjoint", []string{"+44"}, []string{},
			nil, []string{"+447700900123", "+919876543210"}},
	} {
		spec := validSpec()
		spec.AllowedPrefixes = tc.trunk
		mustPut(t, r, agency, "main", spec)
		tgt, ok := r.Target(core.TrunkKey{Consumer: agency, ID: "main"})
		if !ok {
			t.Fatal("no target")
		}
		if !slices.Equal(tgt.AllowedPrefixes, tc.effective) {
			t.Errorf("%s: effective prefixes %q, want %q", tc.name, tgt.AllowedPrefixes, tc.effective)
		}
		for _, n := range tc.allowed {
			if !tgt.DestinationAllowed(n) {
				t.Errorf("%s: %s refused", tc.name, n)
			}
		}
		for _, n := range tc.refused {
			if tgt.DestinationAllowed(n) {
				t.Errorf("%s: %s allowed", tc.name, n)
			}
		}
		dt, err := r.DialTarget(core.TrunkKey{Consumer: agency, ID: "main"})
		if err != nil || !slices.Equal(dt.AllowedPrefixes, tc.effective) {
			t.Errorf("%s: DialTarget prefixes %q %v", tc.name, dt.AllowedPrefixes, err)
		}
		// The trunk's own view still shows what the consumer configured.
		v, _ := r.Get(agency, "main")
		if want := append([]string{}, tc.trunk...); !slices.Equal(v.AllowedPrefixes, want) {
			t.Errorf("%s: view allowed_prefixes %q, want %q", tc.name, v.AllowedPrefixes, want)
		}
	}

	// Without an edge-wide list, the trunk's list applies alone (empty: any number).
	r2, _ := newTestRegistry(t, res, nil)
	mustPut(t, r2, agency, "main", validSpec())
	tgt, _ := r2.Target(core.TrunkKey{Consumer: agency, ID: "main"})
	if !tgt.DestinationAllowed("+447700900123") || len(tgt.AllowedPrefixes) != 0 {
		t.Errorf("no allowlists: %q", tgt.AllowedPrefixes)
	}
}

func TestAllowedCallerIDs(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	r, _ := newTestRegistry(t, res, nil)
	spec := validSpec()
	spec.AllowedCallerIDs = []string{"+918045", "+912261"}
	v := mustPut(t, r, agency, "main", spec)
	if !slices.Equal(v.AllowedCallerIDs, spec.AllowedCallerIDs) {
		t.Errorf("view allowed_caller_ids %q", v.AllowedCallerIDs)
	}
	tgt, _ := r.Target(core.TrunkKey{Consumer: agency, ID: "main"})
	for n, want := range map[string]bool{"+918045671234": true, "+912261000000": true, "+919876543210": false, "+44": false} {
		if got := tgt.CallerIDAllowed(n); got != want {
			t.Errorf("CallerIDAllowed(%s) = %v", n, got)
		}
	}
	mustPut(t, r, agency, "any", validSpec())
	tgt, _ = r.Target(core.TrunkKey{Consumer: agency, ID: "any"})
	if v, _ := r.Get(agency, "any"); v.AllowedCallerIDs == nil || len(v.AllowedCallerIDs) != 0 {
		t.Errorf("unset allowed_caller_ids must view as [], got %#v", v.AllowedCallerIDs)
	}
	if !tgt.CallerIDAllowed("+447700900123") {
		t.Error("empty allowed_caller_ids refuses a caller id")
	}

	for _, tc := range []struct {
		ids     []string
		field   string
		problem string
	}{
		{[]string{"918045"}, "allowed_caller_ids[0]", ProblemPattern},
		{[]string{"+91", "+"}, "allowed_caller_ids[1]", ProblemPattern},
		{make([]string, 65), "allowed_caller_ids", ProblemMaxItems},
	} {
		s := validSpec()
		s.AllowedCallerIDs = tc.ids
		for i := range s.AllowedCallerIDs {
			if s.AllowedCallerIDs[i] == "" && tc.problem == ProblemMaxItems {
				s.AllowedCallerIDs[i] = "+91"
			}
		}
		_, _, err := r.Put(context.Background(), agency, "bad", s)
		var ve *ValidationError
		if !errors.As(err, &ve) || !slices.ContainsFunc(ve.Fields, func(f *FieldError) bool { return f.Field == tc.field && f.Problem == tc.problem }) {
			t.Errorf("%q: %v, want %s %s", tc.ids, err, tc.field, tc.problem)
		}
	}
}

// A PUT with exactly the stored settings (and the same resolved addresses) changes
// nothing: no restart of probes or REGISTER, state and updated_at kept, OnPut not called.
// Any difference, including new DNS answers, is a full replace.
func TestIdenticalPutIsNoop(t *testing.T) {
	res := newResolver("sip.carrier.test", []netip.Addr{pubA})
	clock := newFakeClock()
	puts := 0
	prober := &fakeProber{}
	r, _ := newTestRegistry(t, res, func(c *Config) {
		c.Clock = clock
		c.Prober = prober
		c.Jitter = func(time.Duration, bool) time.Duration { return time.Second }
		c.OnPut = func(core.TrunkKey, bool) { puts++ }
	})
	spec := validSpec()
	spec.Options = &OptionsSpec{Enabled: ptr(true), IntervalS: ptr(10)}
	first := mustPut(t, r, agency, "main", spec)
	waitFor(t, "first probe scheduled", func() bool { return clock.pending() == 1 })
	clock.Advance(time.Second)
	waitFor(t, "trunk up", func() bool { v, _ := r.Get(agency, "main"); return v.State == StateUp })
	key := core.TrunkKey{Consumer: agency, ID: "main"}
	gen := func() uint64 { tg, _ := r.Target(key); return tg.Generation }
	g1 := gen()

	clock.Advance(time.Minute)
	again := validSpec()
	again.Options = &OptionsSpec{Enabled: ptr(true), IntervalS: ptr(10)}
	second, created, err := r.Put(context.Background(), agency, "main", again)
	if err != nil || created {
		t.Fatalf("identical PUT: created %v err %v", created, err)
	}
	if second.State != StateUp || gen() != g1 || puts != 1 ||
		time.Time(second.UpdatedAt) != time.Time(first.UpdatedAt) {
		t.Errorf("identical PUT reset the trunk: state %s gen %d→%d puts %d updated %v→%v",
			second.State, g1, gen(), puts, first.UpdatedAt, second.UpdatedAt)
	}

	// A different password is a change.
	again.Auth.Password = core.Secret("another-password")
	third, _, err := r.Put(context.Background(), agency, "main", again)
	if err != nil || third.State != StateUnknown || gen() == g1 || puts != 2 {
		t.Errorf("changed PUT: state %s gen %d puts %d err %v", third.State, gen(), puts, err)
	}
	// So is a new DNS answer for the same settings.
	g3 := gen()
	res.set("sip.carrier.test", pubB)
	fourth, _, err := r.Put(context.Background(), agency, "main", again)
	if err != nil || gen() == g3 || puts != 3 || fourth.ResolvedAddresses[0] != pubB.String() {
		t.Errorf("re-resolved PUT: gen %d puts %d %v err %v", gen(), puts, fourth.ResolvedAddresses, err)
	}
}
