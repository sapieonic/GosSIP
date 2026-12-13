package app

import (
	"net/netip"
	"testing"
)

func TestLateKnownDialog(t *testing.T) {
	var l lateKnownDialog
	b := func(s string) []byte { return []byte(s) }
	if l.known(b("a"), b("t")) {
		t.Error("known before the layer is bound")
	}
	l.set(func(id, tag []byte) bool { return string(id) == "a" && string(tag) == "t" })
	if !l.known(b("a"), b("t")) || l.known(b("b"), b("t")) || l.known(b("a"), b("u")) {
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
	if id := []byte("no-such-call-id@example"); a.knownDialog.known(id, nil) || a.knownDialog.known(id, []byte("tag")) {
		t.Error("unknown Call-ID reported as known")
	}
	if a.connInUse.l.Load() != a.layer {
		t.Fatal("ConnInUse not bound to the dialog layer")
	}
	if a.connInUse.inUse(netip.MustParseAddrPort("192.0.2.1:5060")) {
		t.Error("connection with no dialog reported in use")
	}
}
