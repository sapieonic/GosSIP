package edge

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/sapieonic/gossip/internal/control/api"
)

func TestFake(t *testing.T) {
	f := &Fake{}
	ctx := context.Background()
	h, x, err := f.Health(ctx)
	if err != nil || h.BootId != FakeBootID || x.Status != 200 {
		t.Fatalf("Health = %+v %+v %v", h, x, err)
	}
	if _, _, err := f.PutTrunk(ctx, "t1", api.TrunkPutRequest{}); !errors.Is(err, ErrNotScripted) {
		t.Fatalf("unscripted PutTrunk err = %v", err)
	}
	if _, _, err := f.AdminHealth(ctx); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("AdminHealth err = %v", err)
	}
	f.PutTrunkFn = func(_ context.Context, id string, _ api.TrunkPutRequest) (*api.Trunk, Exchange, error) {
		return &api.Trunk{Id: id}, Exchange{Status: 201}, nil
	}
	if tr, _, err := f.PutTrunk(ctx, "t2", api.TrunkPutRequest{}); err != nil || tr.Id != "t2" {
		t.Fatalf("scripted PutTrunk = %+v %v", tr, err)
	}
	var seen []string
	f.OnBootID(func(id string) { seen = append(seen, id) })
	f.EmitBootID("boot_x")
	if !slices.Equal(seen, []string{"boot_x"}) {
		t.Fatalf("boot ids = %v", seen)
	}
	want := []string{"Health", "PutTrunk t1", "AdminHealth", "PutTrunk t2"}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("Calls = %v", got)
	}
}

func TestSelect(t *testing.T) {
	s := []Sample{
		{Labels: map[string]string{"consumer": "testportal", "direction": "outbound"}, Value: 1},
		{Labels: map[string]string{"consumer": "none"}, Value: 2},
	}
	if got := Select(s, map[string]string{"consumer": "testportal"}); len(got) != 1 || got[0].Value != 1 {
		t.Fatalf("Select = %+v", got)
	}
}
