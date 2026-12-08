package callbacks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// TimestampLayout is the contract's timestamp format: RFC 3339 in UTC with exactly three
// fractional digits (common.json#/$defs/Timestamp).
const TimestampLayout = "2006-01-02T15:04:05.000Z"

// Timestamp is a point in time encoded as a contract timestamp. The zero value encodes as
// JSON null, so the same type serves required and nullable fields; a required field left
// zero fails schema validation.
type Timestamp struct{ time.Time }

// At returns t as a Timestamp.
func At(t time.Time) Timestamp { return Timestamp{t} }

// String returns the contract form of t, or "" when t is zero.
func (t Timestamp) String() string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(TimestampLayout)
}

// MarshalJSON implements json.Marshaler.
func (t Timestamp) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(t.String())
}

// UnmarshalJSON implements json.Unmarshaler. It accepts null (zero value) or a contract
// timestamp.
func (t *Timestamp) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		*t = Timestamp{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.Parse(TimestampLayout, s)
	if err != nil {
		return fmt.Errorf("callbacks: timestamp %q: %w", s, err)
	}
	*t = Timestamp{v}
	return nil
}
