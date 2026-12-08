package dids

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// TestTrunkDeleteRacingDIDPut races trunk DELETEs against DID PUTs on the
// same trunk: whatever the interleaving, a deleted trunk is left with no DID,
// and a refused DELETE reports DIDs that exist.
func TestTrunkDeleteRacingDIDPut(t *testing.T) {
	var tbl *Table
	reg := trunks.New(trunks.Config{
		Guard:  trunks.PublicGuard{}.AllowLoopbackForTests(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DIDs:   didCheckerFunc(func(c core.ConsumerID, id string) int { return tbl.DIDCount(c, id) }),
	})
	t.Cleanup(reg.Close)
	tbl = New(Config{Trunks: reg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	spec := trunks.Spec{
		Host: "127.0.0.1", Transport: "udp", Auth: trunks.AuthSpec{Mode: trunks.AuthIP},
		NumberFormat: "e164_plus", CallerIDHeader: "from", MaxChannels: 1, CPS: 1,
	}
	const rounds, putters = 300, 4
	var wg sync.WaitGroup
	for i := range rounds {
		id := fmt.Sprintf("t%d", i)
		if _, _, err := reg.Put(t.Context(), agency, id, spec); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			start := make(chan struct{})
			var inner sync.WaitGroup
			var delErr error
			inner.Go(func() {
				<-start
				delErr = reg.Delete(agency, id)
			})
			for j := range putters {
				inner.Go(func() {
					<-start
					number := fmt.Sprintf("+9180%04d%04d", i, j)
					if _, _, err := tbl.Put(agency, number, Spec{TrunkID: id}); err != nil && !errors.Is(err, ErrTrunkNotFound) {
						t.Errorf("DID put: %v", err)
					}
				})
			}
			close(start)
			inner.Wait()
			n := tbl.DIDCount(agency, id)
			_, exists := reg.Get(agency, id)
			var inUse *trunks.InUseError
			switch {
			case delErr == nil && (exists || n != 0):
				t.Errorf("trunk %s deleted, but exists=%v with %d DIDs", id, exists, n)
			case errors.As(delErr, &inUse) && (!exists || n < inUse.DIDCount):
				t.Errorf("trunk %s delete refused for %d DIDs, but exists=%v with %d", id, inUse.DIDCount, exists, n)
			case delErr != nil && !errors.As(delErr, &inUse):
				t.Errorf("trunk %s delete: %v", id, delErr)
			}
		})
	}
	wg.Wait()
}
