package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/rtp"
	"github.com/sapieonic/gossip/internal/telemetry"
)

// resourceErrors are the allocation failures that mean "out of capacity, retry soon" and
// the details.limit each must be reported as. The OS errors are wrapped the way net.ListenUDP
// returns them.
func resourceErrors() []struct {
	name  string
	err   error
	limit string
} {
	sysErr := func(e syscall.Errno) error {
		return fmt.Errorf("rtp: bind: %w", &net.OpError{Op: "listen", Net: "udp", Err: os.NewSyscallError("socket", e)})
	}
	return []struct {
		name  string
		err   error
		limit string
	}{
		{"pool exhausted", fmt.Errorf("wrapped: %w", rtp.ErrPoolExhausted), "rtp_ports"},
		{"EMFILE", sysErr(syscall.EMFILE), "system_resources"},
		{"ENFILE", sysErr(syscall.ENFILE), "system_resources"},
		{"ENOBUFS", sysErr(syscall.ENOBUFS), "system_resources"},
	}
}

// Running out of RTP ports or file descriptors is a capacity refusal, not an internal
// error: 503 capacity_exceeded with details.limit and retry_after_s 1, counted in
// sip_limit_refusals_total, before any INVITE, with the channel lease released.
func TestDialResourceExhaustionIsCapacityExceeded(t *testing.T) {
	for _, tt := range resourceErrors() {
		t.Run(tt.name, func(t *testing.T) {
			var mt *telemetry.Metrics
			r := newRig(t, withMetrics(t, &mt))
			r.alloc.err = tt.err
			_, err := r.m.Dial(context.Background(), agency, baseReq())
			e := asErr(t, err)
			if e.Code != core.ErrCapacityExceeded || e.RetryAfterS != 1 || e.Details["limit"] != tt.limit {
				t.Fatalf("error %+v, want capacity_exceeded limit %s retry 1", e, tt.limit)
			}
			if !errors.Is(err, tt.err) {
				t.Fatal("cause not kept for logs")
			}
			if got := counterSum(t, mt, "sip_limit_refusals_total", map[string]string{"consumer": string(agency), "limit": tt.limit}); got != 1 {
				t.Fatalf("sip_limit_refusals_total{limit=%s} = %v", tt.limit, got)
			}
			if len(r.uac.dlgs) != 0 {
				t.Fatal("INVITE sent")
			}
			r.checkReleased()
		})
	}
}

// Any other allocation failure stays an internal error.
func TestDialOtherAllocationFailureIsInternal(t *testing.T) {
	r := newRig(t)
	r.alloc.err = &net.OpError{Op: "listen", Net: "udp", Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	_, err := r.m.Dial(context.Background(), agency, baseReq())
	if codeOf(err) != core.ErrInternalError {
		t.Fatalf("error %v", err)
	}
	r.checkReleased()
}

// Inbound: SIP 503 with Retry-After 1, counted as an inbound capacity_exceeded refusal in
// sip_invites_total and in sip_limit_refusals_total{limit}.
func TestInboundResourceExhaustionRefused(t *testing.T) {
	for _, tt := range resourceErrors() {
		t.Run(tt.name, func(t *testing.T) {
			var mt *telemetry.Metrics
			r := newInRig(t, withMetrics(t, &mt))
			r.alloc.err = tt.err
			d := newFakeInDialog()
			r.m.AcceptInbound(d, InboundRoute{DID: testDID("")})
			if got := d.rejected(); len(got) != 1 || got[0] != 503 || d.extra[0][0].Name() != "Retry-After" || d.extra[0][0].Value() != "1" {
				t.Fatalf("rejects %v", got)
			}
			if got := counterSum(t, mt, "sip_invites_total", map[string]string{"direction": "inbound", "result": "capacity_exceeded"}); got != 1 {
				t.Fatalf("sip_invites_total = %v", got)
			}
			if got := counterSum(t, mt, "sip_limit_refusals_total", map[string]string{"consumer": string(agency), "limit": tt.limit}); got != 1 {
				t.Fatalf("sip_limit_refusals_total{limit=%s} = %v", tt.limit, got)
			}
			if got := counterSum(t, mt, "sip_final_responses_total", map[string]string{"direction": "inbound", "code": "503"}); got != 1 {
				t.Fatalf("sip_final_responses_total{inbound,503} = %v, want 1", got)
			}
			if len(r.offers.calls) != 0 {
				t.Fatal("offer sent")
			}
			r.checkReleased()
		})
	}
}
