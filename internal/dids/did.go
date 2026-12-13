package dids

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/sapieonic/gossip/internal/core"
	"github.com/sapieonic/gossip/internal/trunks"
)

// Errors returned by Table.Put.
var (
	// ErrOwnedByOther: another consumer owns the number (409
	// did_owned_by_other_consumer). The owner is never named.
	ErrOwnedByOther = errors.New("dids: number is owned by another consumer")
	// ErrTrunkNotFound: trunk_id is not one of the caller's trunks (404
	// not_found with details.resource = trunk).
	ErrTrunkNotFound = errors.New("dids: trunk not found")
)

// PrefixError: the number is outside the consumer's operator-set DID prefixes (403
// destination_not_allowed, details.reason did_outside_consumer_prefixes; ADR 0039).
type PrefixError struct {
	Number   string
	Prefixes []string
}

func (e *PrefixError) Error() string {
	return "dids: number is outside the consumer's DID prefixes"
}

// Spec is the body of PUT /v1/dids/{number} (api/openapi.yaml
// DidPutRequest). Optional fields are pointers so that an explicit value
// can be told apart from an absent one.
type Spec struct {
	TrunkID        string  `json:"trunk_id"`
	OfferURL       *string `json:"offer_url,omitempty"`
	FallbackClipID *string `json:"fallback_clip_id,omitempty"`
}

// DID is one entry of the table. It encodes as api/openapi.yaml Did.
type DID struct {
	Number   string // E.164 with '+'
	Consumer core.ConsumerID
	TrunkID  string // one of Consumer's trunks
	// OfferURL overrides the consumer's inbound offer URL; "" means use
	// the consumer's configured one.
	OfferURL string
	// FallbackClipID is played when the offer gets no valid answer in
	// time; "" means none (the call gets 480).
	FallbackClipID string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Trunk returns the key of the trunk that delivers the number.
func (d DID) Trunk() core.TrunkKey { return core.TrunkKey{Consumer: d.Consumer, ID: d.TrunkID} }

// didJSON is the wire shape of Did.
type didJSON struct {
	Number         string           `json:"number"`
	Consumer       core.ConsumerID  `json:"consumer"`
	TrunkID        string           `json:"trunk_id"`
	OfferURL       *string          `json:"offer_url"`
	FallbackClipID *string          `json:"fallback_clip_id"`
	CreatedAt      trunks.Timestamp `json:"created_at"`
	UpdatedAt      trunks.Timestamp `json:"updated_at"`
}

// MarshalJSON implements json.Marshaler with the contract's Did shape:
// absent offer_url and fallback_clip_id are null, times have milliseconds.
func (d DID) MarshalJSON() ([]byte, error) {
	return json.Marshal(didJSON{
		Number:         d.Number,
		Consumer:       d.Consumer,
		TrunkID:        d.TrunkID,
		OfferURL:       nullable(d.OfferURL),
		FallbackClipID: nullable(d.FallbackClipID),
		CreatedAt:      trunks.Timestamp(d.CreatedAt),
		UpdatedAt:      trunks.Timestamp(d.UpdatedAt),
	})
}

// List is api/openapi.yaml DidList, the body of GET /v1/dids.
type List struct {
	Items      []DID   `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// NewList wraps one page of Table.List for encoding.
func NewList(items []DID, next string) List {
	if items == nil {
		items = []DID{}
	}
	return List{Items: items, NextCursor: nullable(next)}
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
