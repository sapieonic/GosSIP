package core

import "regexp"

// consumerIDPattern is common.json#/$defs/ConsumerId.
var consumerIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// ConsumerID identifies a consumer (a product using the edge), for example
// "agency" or "voice-core". Set by the operator in configuration.
type ConsumerID string

// Valid reports whether id matches the contract pattern ^[a-z][a-z0-9-]{1,31}$.
func (id ConsumerID) Valid() bool { return consumerIDPattern.MatchString(string(id)) }

// String returns the identifier.
func (id ConsumerID) String() string { return string(id) }

// TrunkKey identifies a trunk. Trunk ids are scoped by consumer: the same id
// under two consumers names two different trunks.
type TrunkKey struct {
	Consumer ConsumerID
	ID       string
}

// String renders the key as "consumer/id" for logs.
func (k TrunkKey) String() string { return string(k.Consumer) + "/" + k.ID }
