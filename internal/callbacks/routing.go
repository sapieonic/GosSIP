package callbacks

import (
	"iter"

	"github.com/sapieonic/gossip/internal/core"
)

// NewEventID returns a new event id: "evt_" followed by a ULID.
func NewEventID() string { return "evt_" + core.NewULID() }

// CallbackURLs are the per-call URL overrides from the dial request or the inbound offer
// answer (common.json#/$defs/CallbackUrls). Empty fields are unset.
type CallbackURLs struct {
	Default       string `json:"default,omitempty"`
	Ringing       string `json:"ringing,omitempty"`
	Answer        string `json:"answer,omitempty"`
	Hangup        string `json:"hangup,omitempty"`
	Recording     string `json:"recording,omitempty"`
	InboundStatus string `json:"inbound-status,omitempty"`
}

// Fields yields each of u's URLs as its JSON name (as in callback_urls) and a pointer to
// it, set or not, so that one loop can check or clear them all.
func (u *CallbackURLs) Fields() iter.Seq2[string, *string] {
	return func(yield func(string, *string) bool) {
		_ = yield("default", &u.Default) &&
			yield("ringing", &u.Ringing) &&
			yield("answer", &u.Answer) &&
			yield("hangup", &u.Hangup) &&
			yield("recording", &u.Recording) &&
			yield("inbound-status", &u.InboundStatus)
	}
}

// For returns the per-call URL for event, falling back to Default; "" when neither is set.
func (u CallbackURLs) For(event EventName) string {
	var specific string
	switch event {
	case EventRinging:
		specific = u.Ringing
	case EventAnswer:
		specific = u.Answer
	case EventHangup:
		specific = u.Hangup
	case EventRecording:
		specific = u.Recording
	case EventInboundStatus:
		specific = u.InboundStatus
	}
	if specific != "" {
		return specific
	}
	return u.Default
}

// ResolveURL applies the contract's resolution order: the event-specific per-call URL,
// else the per-call default, else the consumer's configured callback URL.
func ResolveURL(event EventName, urls CallbackURLs, consumerDefault string) string {
	if u := urls.For(event); u != "" {
		return u
	}
	return consumerDefault
}

// Consumer is what the callbacks package needs to know about a consumer.
type Consumer struct {
	ID core.ConsumerID
	// CallbackSecrets are the one or two active signing secrets, oldest first.
	CallbackSecrets []core.Secret
	// CallbackURL is the operator-configured default callback URL ("" if none).
	CallbackURL string
}

func (c Consumer) secrets() []string {
	out := make([]string, 0, len(c.CallbackSecrets))
	for _, s := range c.CallbackSecrets {
		out = append(out, s.Reveal())
	}
	return out
}

// Consumers looks up consumers by id. It is called for every delivery attempt, so a
// configuration reload (secret rotation) takes effect on the next attempt.
type Consumers interface {
	Consumer(id core.ConsumerID) (Consumer, bool)
}

// ConsumerMap is a static Consumers implementation.
type ConsumerMap map[core.ConsumerID]Consumer

// Consumer implements Consumers.
func (m ConsumerMap) Consumer(id core.ConsumerID) (Consumer, bool) {
	c, ok := m[id]
	return c, ok
}
