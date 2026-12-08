package control

import (
	"context"
	"net/http"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// dids returns the DID backend, or not_implemented while it is not wired (before phase 3).
func (s *Server) dids() (DIDs, error) {
	if s.opts.DIDs == nil {
		return nil, &Error{Code: core.ErrNotImplemented, Message: "DIDs are not enabled on this edge"}
	}
	return s.opts.DIDs, nil
}

func (h *strict) ListDids(ctx context.Context, req api.ListDidsRequestObject) (api.ListDidsResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	d, err := h.s.dids()
	if err != nil {
		return nil, err
	}
	f := DIDFilter{Page: pageOf(req.Params.Limit, req.Params.Cursor)}
	if req.Params.TrunkId != nil {
		f.TrunkID = *req.Params.TrunkId
	}
	list, err := d.List(ctx, c, f)
	if err != nil {
		return nil, err
	}
	if list.Items == nil {
		list.Items = []api.Did{}
	}
	return jsonResponse(http.StatusOK, list)
}

func (h *strict) PutDid(ctx context.Context, req api.PutDidRequestObject) (api.PutDidResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	d, err := h.s.dids()
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, &Error{Code: core.ErrInvalidRequest, Details: map[string]any{"field": "body", "problem": "required"}}
	}
	if u := req.Body.OfferUrl; u != nil {
		if err := h.s.urls.check(c, "offer_url", *u, kindHTTP); err != nil {
			return nil, err
		}
	}
	// The trunk must be one of the caller's own trunks (the DID table checks it too).
	if _, err := h.s.opts.Trunks.Get(ctx, c, req.Body.TrunkId); err != nil {
		return nil, scopeNotFound(err, "trunk", req.Body.TrunkId)
	}
	did, created, err := d.Put(ctx, c, req.Number, *req.Body)
	if err != nil {
		e := toError(err)
		if e.Code == core.ErrDIDOwnedByOtherConsumer && len(e.Details) == 0 {
			// Never name the owner; only echo the number the caller already knows.
			e = &Error{Code: e.Code, Message: "the number belongs to another consumer",
				Details: map[string]any{"number": req.Number}, Err: err}
		}
		return nil, e
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return jsonResponse(status, did)
}

func (h *strict) GetDid(ctx context.Context, req api.GetDidRequestObject) (api.GetDidResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	d, err := h.s.dids()
	if err != nil {
		return nil, err
	}
	did, err := d.Get(ctx, c, req.Number)
	if err != nil {
		return nil, scopeNotFound(err, "did", req.Number)
	}
	return jsonResponse(http.StatusOK, did)
}

func (h *strict) DeleteDid(ctx context.Context, req api.DeleteDidRequestObject) (api.DeleteDidResponseObject, error) {
	c, err := consumerOf(ctx)
	if err != nil {
		return nil, err
	}
	d, err := h.s.dids()
	if err != nil {
		return nil, err
	}
	if err := d.Delete(ctx, c, req.Number); err != nil {
		return nil, scopeNotFound(err, "did", req.Number)
	}
	return &response{status: http.StatusNoContent, header: http.Header{}}, nil
}
