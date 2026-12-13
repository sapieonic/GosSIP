package app

import (
	"net/netip"
	"testing"
)

func TestLateKnownDialog(t *testing.T) {
	var l lateKnownDialog
	if l.known("a", "t") {
		t.Error("known before the layer is bound")
	}
	l.set(func(id, tag string) bool { return id == "a" && tag == "t" })
	if !l.known("a", "t") || l.known("b", "t") || l.known("a", "u") {
		t.Error("lookup not delegated")
	}
}

// TestKnownDialogBoundToLayer: the stack's KnownDialog hook answers from the app's dialog
// layer once New has built it.
func TestKnownDialogBoundToLayer(t *testing.T) {
	a, err := New(testConfig(t), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(t.Context()) })
	if a.knownDialog.f.Load() == nil {
		t.Fatal("KnownDialog not bound to the dialog layer")
	}
	if a.knownDialog.known("no-such-call-id@example", "") || a.knownDialog.known("no-such-call-id@example", "tag") {
		t.Error("unknown Call-ID reported as known")
	}
	if a.connInUse.l.Load() != a.layer {
		t.Fatal("ConnInUse not bound to the dialog layer")
	}
	if a.connInUse.inUse(netip.MustParseAddrPort("192.0.2.1:5060")) {
		t.Error("connection with no dialog reported in use")
	}
}
