package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/sapieonic/gossip/internal/control"
	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// trunkAPI adapts *trunks.Registry to control.Trunks. The registry's Spec decodes from
// the request JSON and its views encode as the contract's shapes, so the conversions go
// through JSON. Errors: *trunks.ValidationError → invalid_request (details.field,
// details.problem), ErrNotFound → not_found, *InUseError → conflict (details.did_count);
// *netguard.HostError passes through (control maps it to invalid_trunk_host).
type trunkAPI struct{ r *trunks.Registry }

var _ control.Trunks = trunkAPI{}

// recode converts between two JSON-compatible shapes.
func recode[T any](in any) (T, error) {
	var out T
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, fmt.Errorf("app: converting %T to %T: %w", in, out, err)
	}
	return out, nil
}

func (t trunkAPI) Put(ctx context.Context, c core.ConsumerID, id string, req api.TrunkPutRequest) (api.Trunk, bool, error) {
	spec, err := recode[trunks.Spec](req)
	if err != nil {
		return api.Trunk{}, false, err
	}
	tr, created, err := t.r.Put(ctx, c, id, spec)
	if err != nil {
		return api.Trunk{}, false, trunkError(err, id)
	}
	out, err := recode[api.Trunk](tr)
	return out, created, err
}

func (t trunkAPI) Get(_ context.Context, c core.ConsumerID, id string) (api.Trunk, error) {
	tr, ok := t.r.Get(c, id)
	if !ok {
		return api.Trunk{}, control.NotFound("trunk", id)
	}
	return recode[api.Trunk](tr)
}

func (t trunkAPI) Delete(_ context.Context, c core.ConsumerID, id string) error {
	if err := t.r.Delete(c, id); err != nil {
		return trunkError(err, id)
	}
	return nil
}

func (t trunkAPI) List(_ context.Context, c core.ConsumerID, p control.Page) (api.TrunkList, error) {
	items, next, err := t.r.List(c, trunks.Page{Limit: p.Limit, Cursor: p.Cursor})
	if err != nil {
		return api.TrunkList{}, trunkError(err, "")
	}
	out := api.TrunkList{Items: make([]api.Trunk, 0, len(items))}
	for _, tr := range items {
		v, err := recode[api.Trunk](tr)
		if err != nil {
			return api.TrunkList{}, err
		}
		out.Items = append(out.Items, v)
	}
	if next != "" {
		out.NextCursor = &next
	}
	return out, nil
}

func (t trunkAPI) Check(ctx context.Context, c core.ConsumerID, id string) (api.TrunkCheckResult, error) {
	res, err := t.r.Check(ctx, c, id)
	if err != nil {
		return api.TrunkCheckResult{}, trunkError(err, id)
	}
	return recode[api.TrunkCheckResult](res)
}

func (t trunkAPI) Health(_ context.Context, c core.ConsumerID, all bool) []api.TrunkHealth {
	var list []trunks.Trunk
	if all {
		list = t.r.All()
	} else {
		cursor := ""
		for {
			page, next, err := t.r.List(c, trunks.Page{Limit: trunks.MaxPageLimit, Cursor: cursor})
			if err != nil {
				break
			}
			list = append(list, page...)
			if next == "" {
				break
			}
			cursor = next
		}
	}
	out := make([]api.TrunkHealth, 0, len(list))
	for _, tr := range list {
		h := api.TrunkHealth{
			Consumer: string(tr.Consumer), Id: tr.ID, State: api.TrunkState(tr.State),
			RegistrationState: api.TrunkHealthRegistrationState(tr.Registration.State),
			ActiveChannels:    tr.ActiveChannels,
		}
		if ts := tr.OptionsStatus.LastCheckedAt; ts != nil {
			at := api.CommonTimestamp(*ts)
			h.LastCheckedAt = &at
		}
		out = append(out, h)
	}
	return out
}

// trunkError maps registry errors to coded control errors.
func trunkError(err error, id string) error {
	var ve *trunks.ValidationError
	if errors.As(err, &ve) {
		f := ve.First()
		return &control.Error{Code: core.ErrInvalidRequest, Message: f.Message,
			Details: map[string]any{"field": f.Field, "problem": f.Problem}, Err: err}
	}
	var iu *trunks.InUseError
	if errors.As(err, &iu) {
		return &control.Error{Code: core.ErrConflict, Message: "trunk is used by DIDs",
			Details: map[string]any{"did_count": iu.DIDCount}, Err: err}
	}
	if errors.Is(err, trunks.ErrNotFound) {
		e := control.NotFound("trunk", id)
		e.Err = err
		return e
	}
	return err
}
