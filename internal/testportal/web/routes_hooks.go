package web

import (
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/hooks"
)

// routesHooks registers the signed edge endpoints under /gossip/ with s.hook (§2.1, §4.5). Owned by WP3.
func (s *Server) routesHooks() {
	h := hooks.New(hooks.Config{
		PublicURL: s.d.Cfg.PublicURL,
		Consumer:  s.d.Cfg.ConsumerID,
		Secrets:   s.d.Cfg.CallbackSecrets,
		Store:     s.d.Store,
		Media:     s.d.Media,
		Clock:     s.d.Clock,
		Log:       s.d.Log,
		// The loop confirms with GET /v1/health and re-pushes on a new boot id (ADR 0044).
		OnEdgeStarted: s.d.Repush.Trigger,
	})
	s.hooks = h
	s.hook("POST "+config.CallbackPath, h.Callbacks, BodyLimit(hooks.CallbackBodyLimit))
	s.hook("POST "+config.OfferPath, h.Offers, BodyLimit(hooks.OfferBodyLimit))
	s.hook("GET "+config.MediaPathPrefix+"{sid}", h.Media)
}
