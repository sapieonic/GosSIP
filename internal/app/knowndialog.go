package app

import (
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
