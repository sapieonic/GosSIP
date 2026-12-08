package dids

import (
	"encoding/base64"
	"encoding/json"

	"github.com/sapieonic/gossip/internal/trunks"
)

// cursor is the decoded form of an opaque list cursor: the page starts
// after this number. It is base64url JSON, as in
// api/fixtures/did-list-response.json.
type cursor struct {
	After string `json:"after"`
}

func encodeCursor(after string) string {
	b, _ := json.Marshal(cursor{After: after}) //nolint:errchkjson // a struct of one string always encodes
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor returns the number after which the page starts ("" for the
// first page) or a *ValidationError for field "cursor".
func decodeCursor(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err == nil {
		var cur cursor
		if json.Unmarshal(b, &cur) == nil && ValidNumber(cur.After) {
			return cur.After, nil
		}
	}
	return "", &ValidationError{Fields: []*FieldError{{
		Field: "cursor", Problem: trunks.ProblemInvalidCursor, Message: "cursor is not a cursor returned by this API",
	}}}
}
