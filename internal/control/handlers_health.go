package control

import (
	"context"
	"net/http"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/core"
)

// Version is reported by /v1/health when Options.Version is empty.
const Version = "0.1.0"

// GetHealth answers without a token (public view), with a consumer token (that consumer and
// its trunks) or with the admin token (every trunk). Always 200 while serving, also when
// draining.
func (h *strict) GetHealth(ctx context.Context, _ api.GetHealthRequestObject) (api.GetHealthResponseObject, error) {
	s := h.s
	p, _ := PrincipalFrom(ctx)
	version := s.opts.Version
	if version == "" {
		version = Version
	}
	out := api.Health{
		Status:    api.HealthStatusOk,
		Version:   version,
		BootId:    s.opts.BootID,
		StartedAt: s.opts.StartedAt,
	}
	if d := s.opts.Drainer.DrainStatus(); d != nil {
		out.Status, out.Draining, out.Drain = api.HealthStatusDraining, true, d
	}
	var trunks []api.TrunkHealth
	switch p.Role {
	case RoleConsumer:
		id := string(p.Consumer)
		out.Consumer = &id
		trunks = s.opts.Trunks.Health(ctx, p.Consumer, false)
	case RoleAdmin:
		trunks = s.opts.Trunks.Health(ctx, "", true)
	}
	if p.Role != RolePublic {
		if trunks == nil {
			trunks = []api.TrunkHealth{}
		}
		out.Trunks = &trunks
	}
	return jsonResponse(http.StatusOK, out)
}

// StartDrain is admin only (enforced by the auth middleware).
func (h *strict) StartDrain(ctx context.Context, req api.StartDrainRequestObject) (api.StartDrainResponseObject, error) {
	s := h.s
	if p, ok := PrincipalFrom(ctx); !ok || p.Role != RoleAdmin {
		return nil, errUnauthorised("this path needs the admin token")
	}
	wait := s.opts.DrainDeadline
	if req.Body != nil && req.Body.DeadlineS != nil {
		wait = time.Duration(*req.Body.DeadlineS) * time.Second
	}
	st, err := s.opts.Drainer.Drain(ctx, s.now().Add(wait))
	if err != nil {
		return nil, err
	}
	if !st.Draining {
		return nil, &Error{Code: core.ErrInternalError, Message: "drain did not start"}
	}
	return jsonResponse(http.StatusAccepted, st)
}
