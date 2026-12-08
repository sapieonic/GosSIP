package trunks

import (
	"encoding/base64"
	"strings"
)

// cursorPrefix versions the opaque cursor format.
const cursorPrefix = "t1:"

// encodeCursor returns the opaque cursor for the page after id.
func encodeCursor(id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(cursorPrefix + id))
}

// decodeCursor returns the id after which the page starts ("" for the first
// page) or a *ValidationError for field "cursor".
func decodeCursor(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err == nil {
		if id, ok := strings.CutPrefix(string(b), cursorPrefix); ok && ValidID(id) {
			return id, nil
		}
	}
	return "", &ValidationError{Fields: []*FieldError{{
		Field: "cursor", Problem: ProblemInvalidCursor, Message: "cursor is not a cursor returned by this API",
	}}}
}
