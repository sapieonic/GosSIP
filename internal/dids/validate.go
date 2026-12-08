package dids

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sapieonic/gossip/internal/trunks"
)

// FieldError is one invalid field; Field and Problem become the details of
// the invalid_request API error. It is the trunk package's type, so the
// control layer maps both the same way.
type FieldError = trunks.FieldError

// Values of FieldError.Problem specific to DIDs. Schema keywords
// (trunks.ProblemRequired, ProblemPattern, ProblemMaxLength, ...) are used
// as they are.
const (
	// ProblemUnknownClip: fallback_clip_id names no installed clip.
	ProblemUnknownClip = "unknown_clip"
	// ProblemNotAllowed: the number is outside the consumer's DID prefixes.
	ProblemNotAllowed = "not_allowed"
)

// ValidationError lists every invalid field of a request, in field order
// (400 invalid_request).
type ValidationError struct {
	Fields []*FieldError
	// cause is a sentinel the error also matches with errors.Is (ErrNumberNotAllowed).
	cause error
}

// Unwrap returns the sentinel this error stands for, if any.
func (e *ValidationError) Unwrap() error { return e.cause }

func notAllowedError() *ValidationError {
	return &ValidationError{cause: ErrNumberNotAllowed, Fields: []*FieldError{{
		Field: "number", Problem: ProblemNotAllowed,
		Message: "number is outside the DID prefixes configured for this consumer",
	}}}
}

// limitError refuses a new DID over the consumer's limit (field number,
// problem limit_reached).
func limitError(limit int) *ValidationError {
	return &ValidationError{Fields: []*FieldError{{
		Field: "number", Problem: trunks.ProblemLimitReached,
		Message: fmt.Sprintf("number cannot be claimed: the consumer already has the maximum of %d DIDs", limit),
	}}}
}

func (e *ValidationError) Error() string {
	msgs := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		msgs[i] = f.Message
	}
	return "invalid DID: " + strings.Join(msgs, "; ")
}

// First returns the first invalid field (the one reported in the API error).
func (e *ValidationError) First() *FieldError { return e.Fields[0] }

// MaxOfferURLLength is HttpUrl's maxLength.
const MaxOfferURLLength = 2048

var (
	// numberPattern is common.json#/$defs/E164.
	numberPattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	// clipPattern is DidPutRequest.fallback_clip_id.
	clipPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	// urlPattern is HttpUrl's pattern; the allowlist is checked by the
	// control layer (ADR 0022).
	urlPattern = regexp.MustCompile(`^https?://`)
)

// ValidNumber reports whether number is E.164 as the API takes it: '+',
// then 7 to 15 digits, the first not 0. The HTTP layer turns a "%2B" path
// segment into '+' before calling the table.
func ValidNumber(number string) bool { return numberPattern.MatchString(number) }

func numberError(field string) *FieldError {
	return &FieldError{Field: field, Problem: trunks.ProblemPattern,
		Message: field + " must be E.164: '+' then 7 to 15 digits, the first not 0"}
}

// validate checks number and spec against the schema.
func validate(number string, s Spec) error {
	var bad []*FieldError
	if !ValidNumber(number) {
		bad = append(bad, numberError("number"))
	}
	switch {
	case s.TrunkID == "":
		bad = append(bad, &FieldError{Field: "trunk_id", Problem: trunks.ProblemRequired, Message: "trunk_id is required"})
	case !trunks.ValidID(s.TrunkID):
		bad = append(bad, &FieldError{Field: "trunk_id", Problem: trunks.ProblemPattern,
			Message: "trunk_id must match ^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$"})
	}
	if u := s.OfferURL; u != nil {
		switch {
		case len(*u) > MaxOfferURLLength:
			bad = append(bad, &FieldError{Field: "offer_url", Problem: trunks.ProblemMaxLength,
				Message: "offer_url must be at most 2048 characters"})
		case !urlPattern.MatchString(*u):
			bad = append(bad, &FieldError{Field: "offer_url", Problem: trunks.ProblemPattern,
				Message: "offer_url must be an http:// or https:// URL"})
		}
	}
	if c := s.FallbackClipID; c != nil && !clipPattern.MatchString(*c) {
		bad = append(bad, &FieldError{Field: "fallback_clip_id", Problem: trunks.ProblemPattern,
			Message: "fallback_clip_id must match ^[a-z0-9][a-z0-9_-]{0,63}$"})
	}
	if len(bad) > 0 {
		return &ValidationError{Fields: bad}
	}
	return nil
}
