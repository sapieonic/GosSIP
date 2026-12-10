package web

import (
	"github.com/sapieonic/gossip/internal/testportal/config"
	"github.com/sapieonic/gossip/internal/testportal/hooks"
	"github.com/sapieonic/gossip/internal/testportal/media"
)

// knownSessions is a media.Sessions that can say whether a stream id is pending
// (media.Manager is one).
type knownSessions interface {
	media.Sessions
	Known(sid string) bool
}

// noKnownStreams wraps a Sessions that cannot say which stream ids exist (the fake): every
// media upgrade is then refused with 404, failing closed.
type noKnownStreams struct{ media.Sessions }

func (noKnownStreams) Known(string) bool { return false }

// routesHooks registers the signed edge endpoints under /gossip/ with s.hook (§2.1, §4.5). Owned by WP3.
func (s *Server) routesHooks() {
	var ms hooks.MediaServer = noKnownStreams{s.d.Media}
	if k, ok := s.d.Media.(knownSessions); ok {
		ms = k
	}
	h := hooks.New(hooks.Config{
		PublicURL: s.d.Cfg.PublicURL,
		Consumer:  s.d.Cfg.ConsumerID,
		Secrets:   s.d.Cfg.CallbackSecrets,
		Store:     s.d.Store,
		Media:     ms,
		Clock:     s.d.Clock,
		Log:       s.d.Log,
	})
	s.hook("POST "+config.CallbackPath, h.Callbacks, BodyLimit(hooks.CallbackBodyLimit))
	s.hook("POST "+config.OfferPath, h.Offers, BodyLimit(hooks.OfferBodyLimit))
	s.hook("GET "+config.MediaPathPrefix+"{sid}", h.Media)
}
