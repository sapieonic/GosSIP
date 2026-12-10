package app

import (
	"net/netip"
	"sync/atomic"

	"github.com/sapieonic/gossip/internal/sip/dialog"
)

// lateKnownDialog is the SIP stack's KnownDialog hook. The stack is built before the dialog
// layer that answers it, so the answer is bound once the layer exists; until then every
// Call-ID is unknown.
type lateKnownDialog struct {
	f atomic.Pointer[func(callID string) bool]
}

func (l *lateKnownDialog) set(f func(callID string) bool) {
	if f != nil {
		l.f.Store(&f)
	}
}

// known reports whether callID belongs to a live or pending dialog. It runs on a transport
// read goroutine and only loads a pointer before calling the layer.
func (l *lateKnownDialog) known(callID string) bool {
	f := l.f.Load()
	return f != nil && (*f)(callID)
}

// knownDialogOf returns the layer's Call-ID lookup (dialog.Layer.HasCallID).
func knownDialogOf(layer *dialog.Layer) func(callID string) bool {
	if layer == nil {
		return nil
	}
	return layer.HasCallID
}

// lateConnInUse is the SIP stack's ConnInUse hook, bound to the dialog layer like
// lateKnownDialog; until then no connection is in use.
type lateConnInUse struct {
	l atomic.Pointer[dialog.Layer]
}

// inUse reports whether a live TCP dialog runs over the connection with remote
// (dialog.Layer.ConnInUse), so the stack keeps it open past its idle timeout.
func (c *lateConnInUse) inUse(remote netip.AddrPort) bool {
	l := c.l.Load()
	return l != nil && l.ConnInUse(remote)
}
