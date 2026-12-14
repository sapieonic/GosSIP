package rtp

import (
	"errors"
	"sync"
	"testing"
)

func TestPortPoolRange(t *testing.T) {
	tests := []struct {
		lo, hi int
		size   int
		err    bool
	}{
		{10000, 19999, 5000, false},
		{10001, 10004, 1, false}, // 10002/10003 only; 10004 has no odd partner
		{10000, 10001, 1, false},
		{10000, 10000, 0, true},
		{20000, 10000, 0, true},
		{80, 100, 0, true},
		{60000, 70000, 0, true},
	}
	for _, tc := range tests {
		p, err := NewPortPool(tc.lo, tc.hi)
		if tc.err {
			if err == nil {
				t.Errorf("%d-%d: want error", tc.lo, tc.hi)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%d-%d: %v", tc.lo, tc.hi, err)
		}
		if p.Size() != tc.size || p.Free() != tc.size {
			t.Errorf("%d-%d: size %d free %d, want %d", tc.lo, tc.hi, p.Size(), p.Free(), tc.size)
		}
	}
}

func TestPortPoolAllocateRelease(t *testing.T) {
	p, err := NewPortPool(10000, 10019) // 10 pairs
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	var order []Pair
	for range 10 {
		pr, err := p.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		if pr.RTP%2 != 0 || pr.RTCP != pr.RTP+1 || pr.RTP < 10000 || pr.RTCP > 10019 {
			t.Fatalf("bad pair %+v", pr)
		}
		if seen[pr.RTP] {
			t.Fatalf("pair %+v allocated twice", pr)
		}
		seen[pr.RTP] = true
		order = append(order, pr)
	}
	if _, err := p.Allocate(); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("err = %v, want ErrPoolExhausted", err)
	}
	// Released pairs come back in release order (tail of the queue).
	p.Release(order[3])
	p.Release(order[3]) // double release is a no-op
	p.Release(Pair{RTP: 30000, RTCP: 30001})
	p.Release(order[7])
	if p.Free() != 2 {
		t.Fatalf("free = %d, want 2", p.Free())
	}
	for _, want := range []Pair{order[3], order[7]} {
		got, err := p.Allocate()
		if err != nil || got != want {
			t.Fatalf("got %+v %v, want %+v", got, err, want)
		}
	}
}

func TestPortPoolReleaseToTail(t *testing.T) {
	p, _ := NewPortPool(10000, 10009) // 5 pairs
	a, _ := p.Allocate()
	p.Release(a)
	// The four never-used pairs come before a again.
	for range 4 {
		got, _ := p.Allocate()
		if got == a {
			t.Fatal("released pair reused before resting pairs")
		}
	}
	if got, _ := p.Allocate(); got != a {
		t.Fatalf("got %+v, want %+v last", got, a)
	}
}

func TestPortPoolShuffled(t *testing.T) {
	p, _ := NewPortPool(10000, 19999)
	inOrder := 0
	prev, _ := p.Allocate()
	for range 99 {
		pr, _ := p.Allocate()
		if pr.RTP == prev.RTP+2 {
			inOrder++
		}
		prev = pr
	}
	if inOrder > 10 {
		t.Fatalf("%d of 99 allocations were sequential; pool not shuffled", inOrder)
	}
}

func TestPortPoolConcurrent(t *testing.T) {
	p, _ := NewPortPool(10000, 10199)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				pr, err := p.Allocate()
				if err != nil {
					continue
				}
				p.Release(pr)
			}
		})
	}
	wg.Wait()
	if p.Free() != p.Size() {
		t.Fatalf("free %d, size %d", p.Free(), p.Size())
	}
}

// The order in which pairs are handed out is not a fixed ring (audit VOIP-7): someone who
// watched one full cycle of allocations (each released at once) cannot predict the next.
func TestPortPoolOrderNotPredictable(t *testing.T) {
	p, err := NewPortPool(10000, 10199) // 100 pairs
	if err != nil {
		t.Fatal(err)
	}
	var seen []int
	for range p.Size() {
		pr, err := p.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, pr.RTP)
		p.Release(pr)
	}
	hits := 0
	for i := range p.Size() {
		pr, _ := p.Allocate()
		if pr.RTP == seen[i] {
			hits++
		}
		p.Release(pr)
	}
	if hits > p.Size()/10 {
		t.Errorf("predicted %d of %d later RTP ports from one observed cycle", hits, p.Size())
	}
}

// A released pair rests: with n pairs free it is not handed out again for at least n/2
// allocations, so late packets of a finished call do not reach the next one (PA-5).
func TestPortPoolReleasedPairRests(t *testing.T) {
	p, _ := NewPortPool(10000, 10199) // 100 pairs
	for round := range 200 {
		a, _ := p.Allocate()
		p.Release(a) // now the newest of 100 free pairs
		for i := range 49 {
			pr, _ := p.Allocate()
			if pr == a {
				t.Fatalf("round %d: released pair reused after %d allocations", round, i)
			}
			p.Release(pr)
		}
	}
}
