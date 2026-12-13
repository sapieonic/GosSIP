package model

import "testing"

func TestTraceIDFromTraceParent(t *testing.T) {
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	for tp, want := range map[string]string{
		"00-" + id + "-00f067aa0ba902b7-01":                       id,
		" 00-" + id + "-00f067aa0ba902b7-00 ":                     id,
		"01-" + id + "-00f067aa0ba902b7-01-extra":                 id, // a later version may add fields
		"00-" + id + "-00f067aa0ba902b7-01-extra":                 "",
		"ff-" + id + "-00f067aa0ba902b7-01":                       "",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01": "",
		"00-" + id + "-0000000000000000-01":                       "",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01": "",
		"00-" + id[:31] + "-00f067aa0ba902b7-01":                  "",
		"":                                                        "", "garbage": "",
	} {
		if got := TraceIDFromTraceParent(tp); got != want {
			t.Errorf("TraceIDFromTraceParent(%q) = %q, want %q", tp, got, want)
		}
	}
}
