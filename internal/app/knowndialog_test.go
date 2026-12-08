package app

import "testing"

func TestLateKnownDialog(t *testing.T) {
	var l lateKnownDialog
	if l.known("a") {
		t.Error("known before the layer is bound")
	}
	l.set(func(id string) bool { return id == "a" })
	if !l.known("a") || l.known("b") {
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
	if a.knownDialog.known("no-such-call-id@example") {
		t.Error("unknown Call-ID reported as known")
	}
}
