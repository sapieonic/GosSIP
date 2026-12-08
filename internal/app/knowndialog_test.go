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
