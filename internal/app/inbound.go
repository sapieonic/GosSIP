package app

import "github.com/sapieonic/gossip/internal/inbound"

// setupInbound routes new INVITEs (T3.4): source → trunk candidates → DID → owning
// consumer → offer, through the call manager's AcceptInbound. While draining the router
// answers 503 with Retry-After.
func (a *App) setupInbound() error {
	r, err := inbound.New(inbound.Config{
		Trunks: a.trunks, DIDs: a.dids, Calls: a.calls,
		DrainRetryAfter: a.opts.DrainRetryAfter,
		Metrics:         a.metrics, Logger: a.log,
		TracerProvider: a.tracerProvider(),
	})
	if err != nil {
		return err
	}
	a.inbound = r
	a.layer.SetInbound(r.Handle)
	a.onUndo(func() { a.layer.SetInbound(nil) })
	return nil
}
