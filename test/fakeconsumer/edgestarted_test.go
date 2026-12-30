package fakeconsumer

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	bootA = "boot_01KBZ3HWBYHHHHHHHHHHHHHHHH"
	bootB = "boot_01KBZ3HWBYJJJJJJJJJJJJJJJJ"
)

func edgeStarted(consumer, eventID, boot, extra string) []byte {
	return []byte(`{"event":"edge-started","event_id":"` + eventID + `","consumer":"` + consumer +
		`","occurred_at":"2026-12-08T09:15:01.240Z","boot_id":"` + boot + `"` + extra + `}`)
}

// TestEdgeStartedRecordedApart: an edge-started event is found by its boot id and never among
// the calls' events or deliveries, whose failure plans do not touch it either; one that names
// it does, and an outage does.
func TestEdgeStartedRecordedApart(t *testing.T) {
	c := New(t, Options{})
	ed := newEdge(c)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	post := func(body []byte, want int) {
		t.Helper()
		if code, _ := ed.mustPost(t, c.CallbackURL(), body); code != want {
			t.Fatalf("status %d, want %d", code, want)
		}
	}
	first := edgeStarted(c.ID(), evtID(1), bootA, "")
	c.FailNextCallbacks(1, http.StatusInternalServerError)
	post(first, http.StatusNoContent)
	c.ClearCallbackFailures()
	c.FailCallbacks(FailurePlan{Event: EventEdgeStarted, Status: http.StatusConflict})
	second := edgeStarted(c.ID(), evtID(2), bootB, "")
	post(second, http.StatusConflict)
	c.SetCallbackOutage(http.StatusServiceUnavailable)
	post(second, http.StatusServiceUnavailable)
	c.EndCallbackOutage()
	post(second, http.StatusNoContent)

	ev, err := c.WaitEdgeStart(ctx, bootB)
	if err != nil || ev.EventID != evtID(2) || ev.BootID() != bootB || ev.CallID != "" {
		t.Fatalf("%+v, %v", ev, err)
	}
	if d, err := c.WaitEdgeStartDeliveries(ctx, 4); err != nil || len(d) != 4 {
		t.Fatalf("deliveries %+v, %v", d, err)
	}
	if n := len(c.EdgeStarts()); n != 2 {
		t.Errorf("%d edge starts, want 2", n)
	}
	if len(c.Events("")) != 0 || len(c.Deliveries("")) != 0 {
		t.Errorf("recorded as a call's: %v %v", c.Events(""), c.Deliveries(""))
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if _, err := c.WaitEdgeStart(short, "boot_01KBZ3HWBYKKKKKKKKKKKKKKKK"); err == nil {
		t.Error("found the start of a process that never announced itself")
	}
}

// TestEdgeStartedViolations: an edge-started event that names a call, in its body or its
// headers, or that goes to a per-call URL breaks the contract.
func TestEdgeStartedViolations(t *testing.T) {
	for _, tc := range []struct {
		name, extra, label, want string
		opts                     []postOpt
	}{
		{"call id in the body", `,"call_id":"` + callA + `"`, "", "per-call field call_id", nil},
		{"sequence in the body", `,"sequence":1`, "", "per-call field sequence", nil},
		{"call id header", "", "", "X-Gossip-Call-Id", []postOpt{func(r *http.Request) { r.Header.Set("X-Gossip-Call-Id", callA) }}},
		{"per-call URL", "", "campaign-7", "want the configured one", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(t, Options{NoAutoFail: true})
			url := c.CallbackURL()
			if tc.label != "" {
				url = c.CallbackURLFor(tc.label)
			}
			newEdge(c).mustPost(t, url, edgeStarted(c.ID(), evtID(1), bootA, tc.extra), tc.opts...)
			vs := c.TakeViolations()
			found := false
			for _, v := range vs {
				found = found || strings.Contains(v.Msg, tc.want)
			}
			if !found {
				t.Errorf("violations %v, want one with %q", vs, tc.want)
			}
		})
	}
}
