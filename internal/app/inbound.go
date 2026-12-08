package app

// inboundHook is where inbound calls get wired (T3.4): internal/inbound routes each new
// INVITE (source → trunk candidates → DID → owning consumer → offer) and hands accepted
// calls to session.Manager.AcceptInbound.
//
// TODO(T3.4): build the inbound router here from a.trunks, a.dids, a.limits, a.callbacks
// (offer client), a.calls and a.metrics, and install it with a.layer.SetInbound. While
// a.calls.Draining() it must answer 503 with Retry-After.
type inboundHook struct{}

// setupInbound wires inbound calls. It is a no-op until internal/inbound exists: the
// dialog layer then answers every new INVITE with 480 Temporarily Unavailable.
func (a *App) setupInbound() error {
	a.inbound = &inboundHook{}
	return nil
}
