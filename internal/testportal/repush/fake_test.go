package repush

import (
	"context"
	"slices"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

func TestFake(t *testing.T) {
	e := &edge.Fake{PutDIDFn: func(_ context.Context, n string, _ api.DidPutRequest) (*api.Did, edge.Exchange, error) {
		return &api.Did{Number: n}, edge.Exchange{Status: 201}, nil
	}}
	f := NewFake(e)
	ctx := context.Background()
	if x, err := f.PushDID(ctx, model.DesiredDID{Number: "+918000000001"}); err != nil || x.Status != 201 {
		t.Fatalf("PushDID = %+v %v", x, err)
	}
	if _, err := f.PushTrunk(ctx, model.DesiredTrunk{ID: "t1"}); err == nil {
		t.Fatal("unscripted edge PutTrunk succeeded")
	}
	f.Trigger()
	if got := f.Pushed(); !slices.Equal(got, []string{"did +918000000001", "trunk t1"}) || f.Triggers() != 1 {
		t.Fatalf("Pushed = %v, triggers %d", got, f.Triggers())
	}
	if f.Status().BootID != edge.FakeBootID {
		t.Fatalf("Status = %+v", f.Status())
	}
}
