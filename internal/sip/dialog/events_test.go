package dialog

import (
	"testing"
	"time"
)

// A 100 Trying processed after the 180 that followed it (sipgo handles each datagram on its
// own goroutine) is coalesced away instead of erasing the ringing.
func TestEventQueueKeepsRingingOverLate100(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []int
		want  int
	}{
		{"late 100 after 180", []int{180, 100}, 180},
		{"180 after 100", []int{100, 180}, 180},
		{"183 after 180", []int{180, 183}, 183},
		{"100 after 100", []int{100, 100}, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newEventQueue()
			defer q.abandon()
			// Fill the channel so the next pushes stay queued and get coalesced.
			for i := range EventBuffer {
				if i%2 == 0 {
					q.push(MediaUpdate{})
				} else {
					q.push(Answered{})
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for len(q.out) < EventBuffer {
				if time.Now().After(deadline) {
					t.Fatal("channel never filled")
				}
				time.Sleep(time.Millisecond)
			}
			q.push(MediaUpdate{}) // held by the run loop: the next pushes stay queued
			for _, c := range tc.codes {
				q.push(Provisional{Code: c})
			}
			var got []int
			for range EventBuffer + 2 {
				select {
				case e := <-q.out:
					if p, ok := e.(Provisional); ok {
						got = append(got, p.Code)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("events missing; provisionals %v", got)
				}
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("provisionals %v, want [%d]", got, tc.want)
			}
		})
	}
}
