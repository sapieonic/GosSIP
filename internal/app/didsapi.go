package app

import (
	"context"
	"errors"

	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/dids"
)

// didAPI adapts *dids.Table to control.DIDs. Errors: ErrOwnedByOther →
// did_owned_by_other_consumer (details.number), ErrTrunkNotFound → not_found
// (details.resource = "trunk"), *dids.ValidationError → invalid_request.
type didAPI struct{ t *dids.Table }

var _ control.DIDs = didAPI{}

func (d didAPI) Put(_ context.Context, c core.ConsumerID, number string, req api.DidPutRequest) (api.Did, bool, error) {
	spec, err := recode[dids.Spec](req)
	if err != nil {
		return api.Did{}, false, err
	}
	did, created, err := d.t.Put(c, number, spec)
	if err != nil {
		return api.Did{}, false, didError(err, number, spec.TrunkID)
	}
	out, err := recode[api.Did](did)
	return out, created, err
}

func (d didAPI) Get(_ context.Context, c core.ConsumerID, number string) (api.Did, error) {
	did, ok := d.t.Get(c, number)
	if !ok {
		return api.Did{}, control.NotFound("did", number)
	}
	return recode[api.Did](did)
}

func (d didAPI) Delete(_ context.Context, c core.ConsumerID, number string) error {
	if !d.t.Delete(c, number) {
		return control.NotFound("did", number)
	}
	return nil
}

func (d didAPI) List(_ context.Context, c core.ConsumerID, f control.DIDFilter) (api.DidList, error) {
	items, next, err := d.t.List(c, dids.Page{Limit: f.Limit, Cursor: f.Cursor, TrunkID: f.TrunkID})
	if err != nil {
		return api.DidList{}, didError(err, "", f.TrunkID)
	}
	return recode[api.DidList](dids.NewList(items, next))
}

func didError(err error, number, trunkID string) error {
	var ve *dids.ValidationError
	if errors.As(err, &ve) {
		f := ve.First()
		return &control.Error{Code: core.ErrInvalidRequest, Message: f.Message,
			Details: map[string]any{"field": f.Field, "problem": f.Problem}, Err: err}
	}
	switch {
	case errors.Is(err, dids.ErrOwnedByOther):
		return &control.Error{Code: core.ErrDIDOwnedByOtherConsumer, Message: "this number belongs to another consumer",
			Details: map[string]any{"number": number}, Err: err}
	case errors.Is(err, dids.ErrTrunkNotFound):
		e := control.NotFound("trunk", trunkID)
		e.Err = err
		return e
	}
	return err
}
