package session

import (
	"context"
	"net/netip"
	"runtime"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/sip"
	"github.com/sapieonic/gossip/internal/sip/dialog"
	"github.com/sapieonic/gossip/internal/trunks"
)

// BenchmarkCallActorTracing measures one short outbound call (INVITE, 180, 486) through the
// actor with tracing off (no provider), on but not sampled, and on and sampled (spans
// built and dropped at End), to show the allocations tracing adds per call.
func BenchmarkCallActorTracing(b *testing.B) {
	for _, bc := range []struct {
		name string
		tp   trace.TracerProvider
	}{
		{"off", nil},
		{"unsampled", sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))},
		{"sampled", sdktrace.NewTracerProvider()},
	} {
		b.Run(bc.name, func(b *testing.B) {
			uac := &fakeUAC{dlgs: make(chan *fakeDialog, 1)}
			m, err := New(Config{
				ExternalIP: netip.MustParseAddr("198.51.100.7"),
				Consumers:  map[core.ConsumerID]Consumer{agency: {ID: agency}},
			}, Deps{
				Trunks: &fakeTrunks{targets: map[core.TrunkKey]trunks.Target{
					{Consumer: agency, ID: trunkID}: {
						Key: core.TrunkKey{Consumer: agency, ID: trunkID}, Host: "sip.carrier.test", Port: 5060,
						Addresses: []netip.Addr{netip.MustParseAddr("203.0.113.9")}, Transport: sip.UDP,
						AllowedPrefixes: []string{"+91"},
					},
				}},
				Limits: &fakeLimits{}, UAC: uac, Streams: &fakeAlloc{}, Sockets: &fakeSockets{},
				Bridges: &fakeBridges{made: make(chan *fakeBridge, 1)}, Callbacks: newFakeCallbacks(),
				Clock: newFakeClock(), TracerProvider: bc.tp,
			})
			if err != nil {
				b.Fatal(err)
			}
			defer m.Close()
			req := baseReq()
			done := make(chan error, 1)
			b.ReportAllocs()
			for b.Loop() {
				go func() {
					_, err := m.Dial(context.Background(), agency, req)
					done <- err
				}()
				d := <-uac.dlgs
				d.push(dialog.Provisional{Code: 180})
				if err := <-done; err != nil {
					b.Fatal(err)
				}
				d.push(dialog.Failed{Code: 486})
				for m.Active() != 0 {
					runtime.Gosched()
				}
			}
		})
	}
}
