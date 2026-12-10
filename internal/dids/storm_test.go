package dids

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// TestTrunkAndDIDStorm runs concurrent PUT, DELETE, GET and List storms on trunks and DIDs
// of two consumers that compete for the same numbers, under trunk and DID quotas (run it
// with -race). While it runs, no reader ever sees another consumer's resource or more
// than a quota allows; afterwards every DID points at an existing trunk of its own
// consumer, each number has one owner, the counts agree, and List agrees with Get.
func TestTrunkAndDIDStorm(t *testing.T) {
	const (
		maxTrunks = 3
		maxDIDs   = 5
		trunkIDs  = 5
		numbers   = 8
		workers   = 6
		ops       = 400
	)
	var tbl *Table
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := trunks.New(trunks.Config{
		Guard:  trunks.PublicGuard{}.AllowLoopbackForTests(),
		Logger: logger,
		DIDs:   didCheckerFunc(func(c core.ConsumerID, id string) int { return tbl.DIDCount(c, id) }),
		Quota:  func(core.ConsumerID) trunks.Quota { return trunks.Quota{MaxTrunks: maxTrunks} },
	})
	t.Cleanup(reg.Close)
	tbl = New(Config{Trunks: reg, Logger: logger, MaxDIDs: func(core.ConsumerID) int { return maxDIDs }})
	spec := trunks.Spec{
		Host: "127.0.0.1", Transport: "udp", Auth: trunks.AuthSpec{Mode: trunks.AuthIP},
		NumberFormat: "e164_plus", CallerIDHeader: "from", MaxChannels: 1, CPS: 1,
	}
	consumers := []core.ConsumerID{agency, voiceCore}
	number := func(i int) string { return fmt.Sprintf("+9180000000%02d", i) }

	var wg sync.WaitGroup
	for w := range workers {
		c := consumers[w%2]
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 42))
			for range ops {
				tid := fmt.Sprintf("t%d", rng.IntN(trunkIDs))
				num := number(rng.IntN(numbers))
				switch rng.IntN(8) {
				case 0, 1:
					_, _, err := reg.Put(t.Context(), c, tid, spec)
					var ve *trunks.ValidationError
					if err != nil && !errors.As(err, &ve) {
						t.Errorf("trunk put: %v", err)
					}
				case 2:
					err := reg.Delete(c, tid)
					var inUse *trunks.InUseError
					if err != nil && !errors.Is(err, trunks.ErrNotFound) && !errors.As(err, &inUse) {
						t.Errorf("trunk delete: %v", err)
					}
				case 3, 4:
					_, _, err := tbl.Put(c, num, Spec{TrunkID: tid})
					var ve *ValidationError
					if err != nil && !errors.Is(err, ErrTrunkNotFound) && !errors.Is(err, ErrOwnedByOther) && !errors.As(err, &ve) {
						t.Errorf("DID put: %v", err)
					}
				case 5:
					tbl.Delete(c, num)
				case 6:
					list, _, err := reg.List(c, trunks.Page{Limit: trunks.MaxPageLimit})
					if err != nil {
						t.Errorf("trunk list: %v", err)
					}
					if len(list) > maxTrunks {
						t.Errorf("%s sees %d trunks, quota %d", c, len(list), maxTrunks)
					}
					for _, tr := range list {
						if tr.Consumer != c {
							t.Errorf("%s listed %s's trunk %s", c, tr.Consumer, tr.ID)
						}
					}
				case 7:
					list, _, err := tbl.List(c, Page{Limit: trunks.MaxPageLimit})
					if err != nil {
						t.Errorf("DID list: %v", err)
					}
					if len(list) > maxDIDs {
						t.Errorf("%s sees %d DIDs, quota %d", c, len(list), maxDIDs)
					}
					for _, d := range list {
						if d.Consumer != c {
							t.Errorf("%s listed %s's DID %s", c, d.Consumer, d.Number)
						}
					}
					if d, ok := tbl.Lookup(num); ok && d.Number != num {
						t.Errorf("Lookup(%s) returned %s", num, d.Number)
					}
				}
			}
		})
	}
	wg.Wait()

	owners := map[string]core.ConsumerID{}
	for _, c := range consumers {
		trs, _, err := reg.List(c, trunks.Page{Limit: trunks.MaxPageLimit})
		if err != nil {
			t.Fatal(err)
		}
		if len(trs) > maxTrunks {
			t.Errorf("%s ends with %d trunks", c, len(trs))
		}
		perTrunk := map[string]int{}
		list, _, err := tbl.List(c, Page{Limit: trunks.MaxPageLimit})
		if err != nil {
			t.Fatal(err)
		}
		if len(list) > maxDIDs {
			t.Errorf("%s ends with %d DIDs", c, len(list))
		}
		var listed []string
		for _, d := range list {
			listed = append(listed, d.Number)
			if prev, ok := owners[d.Number]; ok {
				t.Errorf("%s owned by %s and %s", d.Number, prev, c)
			}
			owners[d.Number] = c
			if _, ok := reg.Get(c, d.TrunkID); !ok {
				t.Errorf("DID %s of %s points at missing trunk %s", d.Number, c, d.TrunkID)
			}
			perTrunk[d.TrunkID]++
		}
		for _, tr := range trs {
			if n := tbl.DIDCount(c, tr.ID); n != perTrunk[tr.ID] {
				t.Errorf("%s/%s: DIDCount %d, listed %d", c, tr.ID, n, perTrunk[tr.ID])
			}
		}
		var got []string
		for i := range numbers {
			if _, ok := tbl.Get(c, number(i)); ok {
				got = append(got, number(i))
			}
		}
		slices.Sort(listed)
		if !slices.Equal(listed, got) {
			t.Errorf("%s: List %v, Get %v", c, listed, got)
		}
	}
	for n, c := range owners {
		if d, ok := tbl.Lookup(n); !ok || d.Consumer != c {
			t.Errorf("Lookup(%s) = %+v, owner %s", n, d, c)
		}
	}
	if tbl.Len() != len(owners) {
		t.Errorf("table holds %d DIDs, owners %d", tbl.Len(), len(owners))
	}
}
