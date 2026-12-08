package media

import (
	"fmt"
	"testing"

	"github.com/sapieonic/gossip/internal/ws"
)

// TestPlayoutPendingMarksCapped (L3): a consumer sending marks behind
// queued audio cannot grow the pending list without bound. Beyond the cap
// the oldest pending mark is echoed early with cleared=true; every mark is
// still echoed exactly once and in order, and a clear never emits more
// echoes than the ws control queue holds.
func TestPlayoutPendingMarksCapped(t *testing.T) {
	const total = 1000
	p, _ := newTestPlayout(0)
	p.push(seqBytes(0, 160)) // audio stays queued: every mark is pending
	var got []echo
	for i := range total {
		p.mark(fmt.Sprintf("m%d", i))
		got = append(got, p.drainOut(nil)...)
		p.mu.Lock()
		pending := len(p.marks) - p.mHead
		capMarks := cap(p.marks)
		p.mu.Unlock()
		if pending > maxPendingMarks || capMarks > 2*maxPendingMarks {
			t.Fatalf("after %d marks: %d pending (cap %d)", i+1, pending, capMarks)
		}
	}
	if len(got) != total-maxPendingMarks {
		t.Fatalf("%d early echoes, want %d", len(got), total-maxPendingMarks)
	}
	p.clear()
	onClear := p.drainOut(nil)
	if len(onClear) > ws.DefaultControlQueue/2 {
		t.Fatalf("clear emitted %d echoes", len(onClear))
	}
	got = append(got, onClear...)
	if len(got) != total {
		t.Fatalf("%d echoes, want %d", len(got), total)
	}
	for i, e := range got {
		if want := (echo{name: fmt.Sprintf("m%d", i), cleared: true}); e != want {
			t.Fatalf("echo %d = %v, want %v", i, e, want)
		}
	}
	if s := p.snapshot(); s.marks != total || s.marksCleared != total || s.marksEvicted != total-maxPendingMarks {
		t.Fatalf("stats %+v", s)
	}
}
