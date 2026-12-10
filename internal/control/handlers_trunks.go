package control

import (
	"context"
	"net/http"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

func pageOf(limit *int, cursor *string) Page {
	p := Page{Limit: DefaultPageLimit}
	if limit != nil {
		p.Limit = *limit
	}
	if cursor != nil {
		p.Cursor = *cursor
	}
	return p
}

func (h *strict) ListTrunks(ctx context.Context, req api.ListTrunksRequestObject) (api.ListTrunksResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	list, err := h.s.opts.Trunks.List(ctx, c, pageOf(req.Params.Limit, req.Params.Cursor))
	if err != nil {
		return nil, err
	}
	if list.Items == nil {
		list.Items = []api.Trunk{}
	}
	return jsonResponse(http.StatusOK, list)
}

func (h *strict) PutTrunk(ctx context.Context, req api.PutTrunkRequestObject) (api.PutTrunkResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, &Error{Code: core.ErrInvalidRequest, Details: map[string]any{"field": "body", "problem": "required"}}
	}
	t, created, err := h.s.opts.Trunks.Put(ctx, c, req.TrunkId, *req.Body)
	if err != nil {
		return nil, err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return jsonResponse(status, t)
}

func (h *strict) GetTrunk(ctx context.Context, req api.GetTrunkRequestObject) (api.GetTrunkResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	t, err := h.s.opts.Trunks.Get(ctx, c, req.TrunkId)
	if err != nil {
		return nil, scopeNotFound(err, "trunk", req.TrunkId)
	}
	return jsonResponse(http.StatusOK, t)
}

func (h *strict) DeleteTrunk(ctx context.Context, req api.DeleteTrunkRequestObject) (api.DeleteTrunkResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.s.opts.Trunks.Delete(ctx, c, req.TrunkId); err != nil {
		return nil, scopeNotFound(err, "trunk", req.TrunkId)
	}
	return &response{status: http.StatusNoContent, header: http.Header{}}, nil
}

func (h *strict) CheckTrunk(ctx context.Context, req api.CheckTrunkRequestObject) (api.CheckTrunkResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	res, err := h.s.opts.Trunks.Check(ctx, c, req.TrunkId)
	if err != nil {
		return nil, scopeNotFound(err, "trunk", req.TrunkId)
	}
	return jsonResponse(http.StatusOK, res)
}
