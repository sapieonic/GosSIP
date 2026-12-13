package trunks

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/netguard"
)

// blockingResolver never answers: it records the deadline of each lookup's context and
// waits for the context to end, as a DNS server that drops queries would.
type blockingResolver struct {
	deadlines chan time.Duration // time left until the deadline; -1: none
}

func (r blockingResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	left := time.Duration(-1)
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl)
	}
	r.deadlines <- left
	if left < 0 {
		// No deadline: answer at once so the test fails instead of hanging.
		return nil, errors.New("lookup without a deadline")
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestPutResolveHasADeadline (audit COV item 5): resolving a trunk host at PUT
// /v1/trunks is bounded by its own deadline, not only by the request's context, so a
// DNS server that never answers cannot hold the request (and its connection) open
// longer than that; the trunk is refused as unresolvable.
func TestPutResolveHasADeadline(t *testing.T) {
	t.Parallel()
	res := blockingResolver{deadlines: make(chan time.Duration, 1)}
	r, src := newTestRegistry(t, nil, func(c *Config) {
		c.Guard = PublicGuard{Resolver: res, Own: []netip.Addr{ownIP}}
	})
	spec := validSpec()
	spec.Host = "slow-dns.test"
	start := time.Now()
	_, _, err := r.Put(context.Background(), agency, "main", spec)
	left := <-res.deadlines
	if left < 0 || left > 5*time.Second {
		t.Fatalf("lookup deadline in %v, want at most 5s", left)
	}
	if took := time.Since(start); took > left+2*time.Second {
		t.Errorf("Put took %v, deadline was %v", took, left)
	}
	var he *netguard.HostError
	if !errors.As(err, &he) || he.Problem != netguard.ProblemUnresolvable {
		t.Fatalf("Put = %v, want an unresolvable host error", err)
	}
	if _, ok := r.Get(agency, "main"); ok || src.count() != 0 {
		t.Fatal("trunk stored or source filter updated")
	}
}
